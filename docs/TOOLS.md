<!--
  This file is an MD-EXPORT of the loomcycle document store — the store is the
  source of truth (/loomcycle/docs/tools). Re-export it after editing the
  store; do not hand-edit here as the primary copy.
-->
# Tools and tool policy

loomcycle exposes tools to agents through a **two-layer default-deny model**: every tool is disabled at the operator layer until env-configured, and every agent gets zero tools at the agent layer until `tools` is set in YAML. Both layers must say "yes" before a tool reaches the model.

This document explains the model end-to-end and what it means for operators wiring up new agents or new tools.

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

`Bash`, `Bashbox` (with its host-command fallback and gbash), the builder sidecar's `mcp__sandbox__*` tools, the `sandbox` and `dev-exec` bundles and the `shell_credentials` agent field were removed in v1.172.0 (RFC GW P15). Use the `Workspace` tool instead: it runs commands, scripts and servers in a workspace on a workspace worker, a process outside the core that holds no credential ([WORKSPACES.md](WORKSPACES.md)). [MIGRATING-FROM-BASH.md](MIGRATING-FROM-BASH.md) maps each tool, variable and field to its replacement.

An operator's config that still grants `Bash` or `Bashbox`, sets `shell_credentials`, or sets one of the six `LOOMCYCLE_BASH*` / `LOOMCYCLE_BASHBOX*` variables refuses the start, naming the line to change. A stored or registered agent definition that names one runs without it, and each of its runs starts with one `capability_inert` event (gate `removed`) naming it; `loomcycle_deprecated_use_total` counts those runs, and `Context op=self` lists the items under `deprecations`. Creating or registering a definition that names one, or forking with an overlay that names one, is refused; a fork that only inherits one has it stripped, and the result says so. ACL rules and hook definitions naming `tool:Bash` stay valid and match nothing.

### Built-ins

Each built-in is registered into the dispatcher at process startup but **refuses every call** until its sandbox is configured. For the file/exec tools that means a bound **volume** (RFC AH); for the network tools, a host allowlist or key. The model sees the tool's spec and may try to call it, but every call comes back with `{"is_error": true, "text": "<tool> ... refuses ..."}`. This deliberate behaviour means the model gets a clear "not configured" signal it can self-correct from, instead of `unknown tool`.

| Tool        | Enabled by                                            |
|-------------|-------------------------------------------------------|
| `Read`      | a bound `volumes:` volume (any mode)                  |
| `Write`     | a bound **rw** `volumes:` volume                      |
| `Edit`      | a bound **rw** `volumes:` volume                      |
| `Grep`      | a bound `volumes:` volume (any mode)                  |
| `Glob`      | a bound `volumes:` volume (any mode)                  |
| `NotebookEdit` | a bound **rw** `volumes:` volume                   |
| `HTTP`      | `LOOMCYCLE_HTTP_HOST_ALLOWLIST=api.example.com,...`   |
| `WebFetch`  | (same allowlist as HTTP — shared backend)             |
| `WebSearch` | `BRAVE_API_KEY=...`                                   |
| `Agent`     | Always registered (server-internal); per-agent `tools` controls who can spawn. |
| `Calc`      | Always registered; needs nothing configured. On for every agent by default (added when a run's tools are resolved, never written into a stored definition); `tools: [..., -Calc]` removes it. Keeps no state; its only I/O is `from`/`to` inside a run, through the agent's own `Read`/`Write`/`Memory`/`Document` tools. See [The `Calc` tool](#the-calc-tool--exact-arithmetic) below and the guide, [CALC.md](CALC.md). |
| `Skill`     | `LOOMCYCLE_SKILLS_ROOT=/path/to/skills` (or skills inlined per-agent via YAML `skills:` map, or the `skill_defs` substrate). Auto-added to every agent that may use a skill (RFC BA); loads bodies on demand. Gated by the agent's `skills:` pattern allowlist. |
| `SkillDef`  | Always registered (v0.8.22). Authoring gated by the agent's `skills:` pattern allowlist (RFC BA — empty = allow all, `-*` = deny all); no extra env var. Storage shared with the rest of the substrate. |
| `VolumeDef` | Always registered (RFC AH Phase 2a/2b). Per-agent `volume_def_scopes:` YAML gate (default-deny) for create/delete/purge; get/list are tenant-scoped reads. `create {ephemeral:true}` provisions a run-scoped volume auto-purged at top-level-run completion; with a `source: {git: …}` it holds one commit of a repository, fetched by the runtime (needs `source:git` in `volume_def_scopes` and `LOOMCYCLE_GIT_SOURCE_HOSTS`). Requires a static volume marked `dynamic_root: true`. Storage shared with the rest of the substrate. |
| `DesignSystemDef` | Always registered (RFC HM Amendment 4). A tenant's own FluidUI design systems, versioned like SkillDef: `create`/`fork`/`get`/`list`/`retire`/`promote`, and `check` (validate and resolve, store nothing). Per-agent `design_def_scopes:` YAML gate (default-deny) for the writes; reads need none. Every agent of the tenant names an active stored design as a surface's `design.system`. See [FLUIDUI.md](FLUIDUI.md#a-tenants-own-design-systems). |
| `Git`       | Always registered. Local repository work needs a bound volume (read ops: any mode; changes: **rw**). The network (clone, fetch, pull, ls_remote) needs `LOOMCYCLE_GIT_SOURCE_HOSTS` and the agent's `git_remote: [fetch]`; push also needs `LOOMCYCLE_GIT_PUSH_HOSTS` and `git_remote: [fetch, push]`. See [The `Git` tool](#the-git-tool). |
| `Workspace` | Always registered; serves workspaces only with `workspace.mode` `remote`, `local` or `local+remote` and an attached workspace worker (mode off: every op is refused `workspaces_off`). Per-agent `workspace: {ops: [read, write, exec], open: true, share: true, templates: true, engine}` grant (default none; narrowed parent ∧ child at spawn). One tool, `op` = `open`, `release`, `list`, `status`, `exec`, `read`, `write`, `edit`, `glob`, `grep`, `share`, `unshare`, `run_cell`, `reset_kernel`, `start`, `stop`, `logs`, `request`, `expose`, `unexpose`, `view`, `checkpoint`, `checkpoints`, `restore`, `delete_checkpoint`, `fork`, `save_template`, `templates`, `delete_template`: a directory on a worker where the agent runs shell commands, the file tools' operations, and Python or Node cells in an interpreter that keeps its variables (RFC GW P5; grant `exec`), and servers that keep running after the call (`start`, `stop`, `logs`; RFC GW §5.3; grant `exec`), with `request` sending one HTTP request to a port a running server of the workspace declared (grant `exec`; never through a share), and `expose` / `unexpose` publishing that port to the run's user as a page at `/v1/workspaces/exposures/<id>/` (grant `expose`, operator switch `workspace.expose`; served to that user's bearer alone, under a sandbox policy; see [WORKSPACES.md](WORKSPACES.md#showing-a-page-to-the-user)); `view` returns a PNG, JPEG, GIF or WebP in the workspace to the model as a picture (RFC GW P10; grant `read`, also through a read share; refused before the call for a model that cannot see images). A workspace belongs to the run that opened it (any other run gets "not found" unless the owner shared it with that run: a run of the same user, `read` or `read_write`, never commands; named `<name>@<owner agent id>`; `Agent op=spawn` takes `workspaces` to share with the child, RFC GW P8) and is deleted when that run ends; a paused or parked run keeps it. **The `host` engine is not a sandbox**: commands run as the worker's OS user with no isolation. The `File` tool moves and converts a workspace's files by reference (`workspace:<name>:<path>`, RFC GW P2), under the same grant and a per-workspace disk quota. `checkpoint` records a workspace's files on its worker and `restore` puts them back (stopping its interpreters and session); `fork` opens a second workspace of the run from a checkpoint or the present files (RFC GW P6; checkpoints count against the disk quota; grants `write`, `write`, `open`); `save_template` keeps a checkpoint as a template (`scope` `user` or `tenant`) the runtime holds as an archive under its data directory, and `open` with `template` starts a workspace from one on any worker with its toolchains (RFC GW P6; grant `workspace.templates`, a tenant template also the tenant value in `memory_scopes`; opening needs `open`). Stripped from MCP-registered agents, like `Write` and `Edit`. On loomcycle's MCP server as the `workspace` meta-tool when the operator sets `workspace.mcp.enabled`: its workspaces belong to the session's token identity (tenant and subject), released when idle, old or when the opening token ends (RFC GW D35; see [WORKSPACES.md](WORKSPACES.md#workspaces-over-the-mcp-server)). See [WORKSPACES.md](WORKSPACES.md), [WORKERS.md](WORKERS.md#workspace-workers) and the `Workspace` help topic. |
| `Memory`    | Storage backend (SQLite default; Postgres opt-in) + per-agent `memory_scopes:` allowlist. |
| `Recall`    | Always registered (RFC CT Phase 1), like `Memory`. Per-agent `tools:[Recall]`. One free-text `Recall(query)` op over **two** sources, merged by score, returning the originals verbatim. (1) The spans this run's context distillation EVICTED — the turns behind a compaction cut, what a recap drops, the reasoning + observation a stateful step discards — harvested into a **run-scoped, in-memory, FIFO-capped** embedded index. That index is built only when the agent sets `context.recall` **and** an embedder is configured; otherwise it is nil and the harvest is a no-op, so an unopted run is byte-identical to before the feature. (2) The agent's durable `Memory`, searched across its permitted scopes (user→agent→tenant) as a silent fallback that only ever ADDs hits — which is why the tool is worth granting even with `context.recall` off. Free text rather than identifiers, because a model queries fluently in plain language and barely reproduces ids or its own exact prior wording. Run-scoped on purpose: indexing every evicted turn into the durable per-scope vector store would pollute the agent's memory and add writes to the distillation hot path. Degrades gracefully — index-only, memory-only, or a clean "nothing matched"; a harvest failure is never fatal. NOT wired on the resume path: a resumed run replays past distillations without harvesting, so nothing double-indexes. See `docs/CONFIGURATION.md` for `context.recall`. |
| `Document`  | Always registered (RFC AK Phase 1). Per-agent `tools:[Document]`. **Requires SQL Memory**. Chunked-graph documents: chunk **bodies+fields** in Memory (keyed by UUID), **structure** (hierarchy/type/status/edges/type-schemas) in SQL Memory (4 tables). 13 ops (document/chunk lifecycle, edges, `query_chunks` with structured filters + `under_path` Path join + a validator-gated `sql:` escape hatch, type defs). Optimistic `revision` on update; delete cascades descendants + their Memory bodies. Names documents in the Path tree (`create_document path:`). Scope **agent/user** (tenant deferred); tenant-isolated via the SQL Memory scope key. |
| `Path`      | Always registered (RFC AL). Per-agent `tools:[Path]`. A Unix-like VFS (`resolve`/`ls`/`stat`/`mkdir`/`mv`/`rm`) over the `dirents` runtime-store table, naming Memory entries / Volume mounts / Documents by tenant-rooted, scope-aware (agent/user/tenant) paths. Resources keep native ids; a dirent is a name, not an authority grant. Paths reject `..`; tenant-isolated. Resources opt in via `Memory.set path:` / `VolumeDef.create mount_at:` / `Document.create_document path:`. |
| `Context`   | Auto-added to every agent unless `disable_context: true` or its `tools:` lists `-Context` (applied after pattern matching, so `["*", -Context]` holds no Context). Read-only runtime introspection; no side effects. 17 ops: `self` / `tools` / `guide` / `doc` / `permissions` / `agents` / `lineage` / `evaluations` / `channels` / `help` / `time` / `compact` / `state` / `capabilities` / `can` / `reach` / `wait`. `self` reports identity + resolved provider/model/sampling, the bound `volumes.bindings`, the non-secret `principal` block (never the bearer), the `server` it is connected to, and a **`loomcycle`** block with the running build (`version` / `commit` / `build_time`, threaded from `main` so it always matches `--version`), and an **`identity`** block — the user row of the run's own subject in its own tenant (`display_name` / `access_mode` / `status`, with a note when `pending` / `created_at`), `auth` (`{gate, amr, auth_time}` from the Web UI session the principal came from, `{gate}` for a gate-issued token, absent for an operator token), `identities` (the linked sign-in accounts, ≤ 16, `{gate, email_verified, email?, last_login_at?}` — `email` only when verified; never the external subject or issuer), its groups with `via`, and `acl {mode, version, baseline, lists[{name, version, bound_to}], missing_acls, removed_tools}`. **`can`** answers "may I?" for the run's own subject — `{action, resource:{type,id}}` or `queries` (≤ 32) — with the same evaluation the access-control gates make; its `decision`/`outcome`/`reasons`/`tenant_floor`/`mode` equal `POST /v1/_authz/evaluation`'s, plus `allowed` (what the gate does under the mode) and `fallback: "scopes"` when no rule decides in compat. **`reach`** (`{type, action}`) lists the unconditional allow and deny selector patterns (`semantics: deny_overrides`, `conditional` when a rule has a condition, `removed_tools` for `tool`). Neither takes a subject or tenant. **`capabilities`** reports what this deployment actually supports — see below. **`wait`** (`{ms, reason?}`) blocks one call while something outside loomcycle finishes — see below. |
| `Identity`  | Always registered. Per-agent `tools:[Identity]`. The read-only directory of the run's tenant: `profile` / `user` / `users` / `group` / `groups` / `can` / `explain` / `held` / `whoami`. Every read is keyed by the run's tenant (never a parameter); a refusal and a miss are the same `identity_not_found`. See *The `Identity` tool* below. |
| `History`   | Always registered (RFC BE). Per-agent `history_scope:` YAML gate (default-deny). Browse/search/annotate PAST chats (a chat = a session). 10 ops (`list`/`get`/`search`/`rename`/`annotate`/`pin`/`archive`/`recap`/`resume`/`related`); `get format:markdown` exports the transcript; `recap` stores a refreshable LLM summary on the chat; `resume` returns a continuation handle; `related` finds semantically similar chats via the vector embedder (gated on an embedder; index fills lazily as chats are recapped/renamed/annotated). Owner-scope-aware — `self`/`user`/`tenant`/`global`, with the owner resolved server-side from the run identity and `global` (cross-tenant) admin-only. Every by-id read folds a cross-scope row to an opaque not-found. Per-chat token/cost/run-count stats included; transcripts are already-redacted at write time. Supersedes the removed `Context op=history`. See `docs/HISTORY.md`. |

`Bash` and `Bashbox` (with gbash and its host-command fallback) were removed in v1.172.0. Commands run in a workspace through the `Workspace` tool; see "Removed: Bash, Bashbox and the sandbox tools" above and [MIGRATING-FROM-BASH.md](MIGRATING-FROM-BASH.md#the-bash-tool).

**`Path` + `Document` are reachable off-run, on every transport (v1.4.0).** Besides being callable in-band by an agent, both are exposed as direct operations — `POST /v1/_path` + `POST /v1/_document` (HTTP), the `Path` / `Document` gRPC RPCs, the LoomCycle MCP meta-tools `path` / `document`, and `client.path()` / `client.document()` in the TS (`@loomcycle/client`) and Python adapters — so a human or UI can co-author the same scoped namespace + documents agents build, without spawning a run. All four surfaces dispatch through one op-discriminated `Connector` method per tool; **scope (agent/user/tenant) and tenant are resolved server-side from the authenticated principal, never the wire**. Both are tenant-confined (`ScopeTenant`; `substrate:admin` also satisfies). See `docs/PATH.md` and `docs/DOCUMENTS.md`.

**`History` is reachable off-run via `POST /v1/_history`, the LoomCycle MCP meta-tool `history`, the gRPC RPC, and the TS/Python adapter twins (RFC BE).** Same posture as Path/Document — one op-discriminated `Connector` method, owner-scope + tenant resolved server-side from the principal, `ScopeTenant`-gated (admin also satisfies), and the cross-tenant `global` scope admin-only. `related` is a new op on the same dispatch (no wire change). See `docs/HISTORY.md`.

**`Evaluation` is reachable off-run via `POST /v1/_evaluation`, the `Evaluation` gRPC RPC, the LoomCycle MCP meta-tool `evaluation`, and the TS (`client.evaluation()` + `submitEvaluation` / `getEvaluation` / `listEvaluationsForRun` / `listEvaluationsForDef` / `aggregateEvaluations`) and Python (`evaluation()` + the snake_case twins) adapters.** All three transports gate on `runs:read` and take the ops a caller may use from ONE grant function (`tools.OffRunEvaluationPolicy`), so they cannot disagree: `substrate:tenant` gets every op (`submit`, `get`, `list_for_run`, `list_for_def`, `aggregate`) inside its own tenant, `substrate:admin` every op in every tenant, and any other token — an isolated `substrate:user`, a tenant member — `submit_self` only. Off a run the caller is not the target run's agent, so `submit_self` never applies there and every op is refused for such a token. Another tenant's evaluation or run reads exactly like one that does not exist. A token held to the run plane (an agent allowlist) is refused on all three.

Sandbox semantics (file tools):
- Paths must resolve **inside** the sandbox root after full `EvalSymlinks` evaluation. Symlinks pointing outside the root are refused. The check cannot be raced: every open, create and rename goes through an `os.Root` opened at the volume's real root and walks the resolved path one directory handle at a time, so a directory swapped for a symlink after the check (by another run on a shared volume, or a host process) is refused rather than followed. Symlinks that stay inside the volume keep working. One trade-off: each directory on the path is opened for reading, so a directory inside a volume that the server may traverse but not list (mode `0100`, or a `0300` drop-box) now refuses `Read` / `Write` / `Edit` / `NotebookEdit` / the `Crypto` tool's volume references with `permission denied`, where opening by path string needed only search permission. Grant read permission on such directories (`0500` / `0700`) if the file tools must reach through them.
- **Relative paths are joined to the bound volume's root, NOT the loomcycle process's current working directory.** A relative `Read`/`Edit`/`Grep`/`Glob`/`Write` path resolves under the volume the call targets (`internal/tools/builtin/sandbox.go` `absUnderRoot`). This is what the model assumes and means agents should pass **relative paths** (e.g. `src/main.go`) regardless of where loomcycle was launched from. `~` is **not** expanded; an absolute path is accepted only if it still resolves inside the root. (The older behaviour joined relative paths to the process CWD, so a relative path could land outside the jail — the offset that scattered files in the experiments harness and made a code-reviewer's `Read internal/store/store.go` resolve into a stray binary at the launch dir.) Agents read their bound volumes at runtime via `Context op=self` (`volumes.bindings`).
- `Write` resolves the **parent** dir (target may not exist yet); `Read`, `Edit`, `Grep`, `Glob`, and `NotebookEdit` resolve the target itself.
- All file writes are atomic via tempfile + same-directory rename.
- `Grep` skips binary files via NUL-byte heuristic on the first 8 KiB; caps output at 256 KiB + `head_limit` (default 100).
- `Glob` supports `**` for recursive segment match; returns paths sorted by mtime DESC, capped at 100 results.
- `NotebookEdit` accepts `replace` / `insert` / `delete` modes; preserves all non-target cells and notebook metadata verbatim.
- **Filesystem Volumes (RFC AH).** Volumes are the **sole** filesystem mechanism — the operator declares a top-level `volumes:` map (named ro/rw roots) and binds an agent via `AgentDef.volumes`; the file/exec tools resolve paths against those volumes. Each of `Read` / `Write` / `Edit` / `Glob` / `Grep` / `NotebookEdit` accepts an optional `"volume"` string argument:
  - **omitted** → the agent's designated default binding (the one marked `default: true`, or the sole binding). Multiple bindings + no designated default → an error listing the available names.
  - **named** → that binding; naming a volume the agent isn't bound to → an error listing the bound volumes.
  - **ro / rw**: `Read` / `Glob` / `Grep` operate on any volume; `Write` / `Edit` / `NotebookEdit` require a `rw` volume (a `ro` target is refused). The unchanged `resolveInsideRoot` containment still applies per-volume — a `..` escape from one volume into another is rejected.
  - **Sandbox-by-default (RFC AH Phase 3).** An agent with **no** volume binding (or a deployment with no `volumes:` config) has **no filesystem access** — every file/exec tool refuses. The legacy `LOOMCYCLE_READ_ROOT` / `WRITE_ROOT` / `BASH_CWD` jail is retired (setting one stops the boot with a migration hint; declare a `default` volume to restore the single shared jail). Sub-agents inherit the **narrow-only** intersection of the parent's volumes. Agents read their bound volumes at runtime via `Context op=self` (`volumes.bindings`: name / mode / default, never the host directory); an unbound agent sees `filesystem: "none …"`. See `docs/CONFIGURATION.md` §9d.
- **`VolumeDef` — dynamic volumes (RFC AH Phase 2a/2b).** The `VolumeDef` tool provisions *dynamic* volumes at runtime: tenant-scoped, mutable, and confined inside an operator-blessed parent (a static volume marked `dynamic_root: true`). Ops: `create {name, mode}` (the path is **runtime-derived** — `<dynamic_root>/<tenant-segment>/<name>`; you supply a name + mode, never a host path; idempotent, mode-updates), `get {name}` / `list` (tenant-scoped reads), `delete {name}` (unmap — **leaves files**), `purge {name}` (unmap **and** delete the directory tree, behind a four-way fence: tenant ownership, re-derive-don't-trust, `EvalSymlinks`-the-real-path, assert-strictly-inside-root). **Phase 2b** adds `create {name, mode, ephemeral:true}` — a **run-scoped** volume at `<dynamic_root>/_ephemeral/<root_run_id>/<name>`, resolvable by the whole creating run tree and **auto-purged when the top-level run completes** (a singleton sweeper backstops crashes); it requires an active run and has no `delete`/`purge` (lifetime is the run). Names must match `^[a-z0-9][a-z0-9_-]{0,63}$`. Gated by per-agent `volume_def_scopes` (`any` / `named:<volume>`; default-deny). An agent binds to a dynamic volume by name exactly like a static one. See `docs/CONFIGURATION.md` §9d.1/§9d.2 and the `volumedef` help topic.
  - **A git source (RFC EJ).** `create {name, ephemeral:true, mode:"ro", source:{git:{url, commit, credential?, diff_base?, outputs?, max_bytes?}}}` fills the new ephemeral volume with one commit of a repository. The runtime fetches it in the process, over HTTPS through the network guard, with the credential (`$cred:` or `$ghapp:`, restricted by `allowed_urls` to the repository) resolved and used in memory only: no tool, no file, no event, no log line and no process a model can drive ever holds the token. That is why it exists: an agent reading code an outsider wrote can be told to print its environment, so a clone run by a shell with the token in its environment would leak it. The volume holds regular files (`0644`), links that stay inside the tree, empty directories for submodules, `_meta/omitted.json`, and with `diff_base` a patch and a per-file summary; never a `.git`. The answer gives counts, not content. Needs `source:git` in `volume_def_scopes` (`any` does not include it) and a host listed in `LOOMCYCLE_GIT_SOURCE_HOSTS`. When the run's user is bound to access-control rules, they must allow `fetch` of `git:<host>/<path>`, as for the Git tool; a refusal is `acl_denied`, naming the verb and the repository. Settings and limits: `docs/CONFIGURATION.md` §9d.2.1.

SSRF semantics (network tools):
- `HostAllowlist` is **suffix-anchored** at a dot boundary: an entry `example.com` matches `example.com` and `api.example.com` but not `evilexample.com`.
- After DNS resolution, **private IPs are hard-blocked regardless of allowlist** — RFC1918, loopback, link-local (including the AWS/GCP metadata service at `169.254.169.254`), multicast, and IPv6 ULAs. This defeats DNS rebinding.
- Redirects re-validate the destination against the same allowlist on every hop.

Response size (network tools):
- `HTTP` returns at most **256 KiB** of response body by default, marked `[truncated at N bytes]` when cut. A call may pass `max_bytes` to ask for more (or less). It is lowered to the operator's ceiling, `LOOMCYCLE_HTTP_MAX_RESPONSE_BYTES` (default 256 KiB, at most 64 MiB), and a cut there reads `[truncated at N bytes; ceiling]`, so the agent sees why. Raising the ceiling changes no call that does not ask: a large body costs the model context. A ceiling below 256 KiB lowers the default too.
- `WebFetch` goes through the same guarded request path but reads up to **2 MiB** of raw page before stripping HTML, so a page whose first few hundred KiB are inline CSS still yields its text; a `<script>`/`<style>` block cut off by that read is dropped rather than returned as text. The stripped text is then cut — on a character boundary, marked `[truncated]` — to the run's context window in tokens, as bytes of text (about a quarter of the window at ~4 bytes a token), never above 256 KiB. The window is the one the model actually runs with — what its provider reports, lowered by `max_context_tokens` when that is set — so an agent with no `max_context_tokens` on a small local model is still sized to that model; only when no window is known at all is it 256 KiB. The optional `max_chars` input (bytes of UTF-8, so multi-byte text cannot overrun the window) asks for less or more, clamped to 1–256 KiB. `max_raw_bytes` asks for a larger (or smaller) raw read, lowered to the larger of the ceiling and 2 MiB, so the ceiling never shrinks WebFetch's own 2 MiB; when that lowered read cuts the page, the text ends in `[truncated at N bytes; ceiling]` instead of `[truncated]`.

Charset (network tools):
- A text body (`text/*`, `application/xml`, `application/*+xml`, `application/json`, `application/javascript`) in a charset other than UTF-8 is decoded to UTF-8, by the first of: the `Content-Type` charset; an XML declaration's `encoding` at the start of the body; for HTML, a `<meta charset>` or `http-equiv` declaration in the first 1 KiB. With none of them, or a label the WHATWG encoding list does not know, the body is returned as it arrives. Decoding happens before the size cap, which counts the decoded bytes and never splits a character.
- `HTTP` adds a last head line `X-Loomcycle-Decoded-From: <charset>` when it decoded the body. An XML prolog is left as it was, so a parser in the agent must ignore its declared `encoding` (it is reading a string).
- A body that is a file is never decoded; the inbox keeps its bytes.

Status (`WebFetch`):
- A page whose status is not 2xx is still returned, after a first line `[status N]`, so a 403 bot-protection page does not read as the article. A 2xx result has no such line.
- `fail_on_status: true` turns a 4xx or 5xx into an error result, `status N from <host>` (a catchable throw in a code-js agent).
- `HTTP` already returns the status line in its head.

#### User-Agent (network tools)

- `HTTP`, `WebFetch` (and its `assets`), `File op=download` / `op=upload` and the `WebSearch` providers send `User-Agent: loomcycle/<version> (+https://github.com/denn-gubsky/loomcycle)` when the request names none. Some sites refuse Go's default `Go-http-client/1.1`.
- `LOOMCYCLE_HTTP_USER_AGENT` replaces that value whole. The default tells every fetched site which loomcycle version runs; set this to hide it.
- A `User-Agent` in an `HTTP` call's `headers` wins, in any letter case. `WebFetch` has no header input, so the model cannot change it.
- A page built by JavaScript may come back as only a "requires JavaScript" notice. The tool does not run scripts; the address is not at fault.

### Per-call access control: Document, Path, CredentialDef

When the caller is bound to access-control rules (`LOOMCYCLE_ACL`, see [CONFIGURATION.md §9b](CONFIGURATION.md)), these three tools ask the caller's rules about the thing each call resolves to, on every call — inside a run (the rules of the principal that started the run's tree, which bind every sub-agent) and on their off-run surfaces (`POST /v1/_document`, `/v1/_path`, `/v1/_credentialdef`, the gRPC RPCs and the MCP `document` / `path` / `credentialdef` tools). A run or call with no rules on it (open mode, a trigger firing under a definition) behaves as before. A refusal is a `permission` tool error naming the verb and the resource.

**Document** asks of `document:<scope>:<path>`, where `path` is each Path-tree name the document is filed under (a document named at two paths must be allowed at both; one filed nowhere answers to the rules on its whole scope):

| Verb | Ops |
|---|---|
| `read` | `get_document`, `get_chunk`, `export_md`, `export_canvas`, `history`, `get_version`, `diff`, `get_asset`, `get_edges`, `list_tags`, `list_types`, `diff_remote` |
| `write` | `create_document`, `import_md`, `import_canvas` (the name the new document is about to get), `create_chunk`, `update_chunk`, `move_chunk` (both parents), `reorder_chunk`, `set_path` (the document and the new name), `add_tags`, `remove_tags`, `define_type`, `set_asset`, `judge_fact`, `supersede_chunk`, `set_remote`, `sync` |
| `delete` | `delete_document`, `delete_chunk` |
| `link` | `link_chunks`, `unlink_chunks` (both ends) |
| `read` + `write` / `link` | `judge_statements` (a judge agent's run only): `read` of each statement's ends to record a verdict, and to rule `write` on the from-document and `link` on both ends, as an operator's ruling asks; a statement it may not read is answered as not found |
| `review` | not a tool op: a member's bulk ruling on proposed relations and its revert (`POST /v1/_statements/rule` / `revert` and their twins), asked of each statement's from-document; held only by a rule naming it ([DOCUMENTS.md](DOCUMENTS.md#reviewing-proposals-in-bulk)) |

An op that reaches a scope's documents without naming them first — `list_facts`, `graph_recall`, `verbatim_answer`, `verification_stats`, `query_chunks`, `backlinks`, `related`, `unlinked_mentions` (read); `upsert_chunk`, `remember` (write); `propose_entity`, `propose_subject` (write, tenant scope) — asks about every document of the scope at once, so it is refused when any rule denies part of the scope or carries a condition only a document can answer. `query_chunks` with a `document_id` and no `sql` is the exception: every filter it takes narrows that one document's chunk list, so it asks `read` of that document, as `get_document` does; with `sql`, or without `document_id`, it reads the whole scope. `across_scopes` also asks `read` of the other scopes it reads. `query_documents`, `documents_summary`, `graph_snapshot` and `search` leave out the documents the caller may not read instead of refusing (a listing is a search). An op the table does not know asks every verb of the whole scope.

**Path** asks of the name the call touches, as the thing it names: a document, a directory (made with `mkdir` or implied by what is under it) or a missing name is `document:<scope>:<path>`; a memory entry is `memory:<scope>`; a volume mount is `volume:<name>`. `resolve` and `stat` ask `read`; `mkdir` and `mv` ask `write` (`mv` of the old and the new name of the entry and of every entry under it); `rm` asks `delete` of the name and, with `recursive`, of every name under it (`write` for a memory entry or volume mount, which have no delete verb). `ls` leaves out what the caller may not read. A deny on `write document:tenant:/kb/secret/**` therefore also stops renaming a document out of `/kb/secret`, moving one in, and moving or removing a directory above it.

**CredentialDef** asks of `credential:<scope>:<name>`: `get` asks `use`; `create` (which also rotates a stored value), `delete`, `set_lend_to`, `generate`, `rotate`, `set_min_version`, `delete_version`, `export_key`, `import_key` and any op the tool does not know ask `manage`; `list` leaves out what the caller may not `use`. A placement (an operator's `create`, `delete`, `list` or `set_lend_to` with a `scope_id`, RFC ID part B) asks `place` instead, of `credential:user:<name>` owned by the target user or `credential:agent:<name>`; no member baseline holds it, and `manage` never implies it. Creating a key held in an external KMS also asks `use` of every `$cred:<name>` its `external` object names, since the key reaches the KMS with them.

### `Read` by line range

`Read` has two modes, chosen by its arguments alone.

- **Whole file.** `{path}` (and `volume`) returns the file from its first byte, up to 256 KiB. A longer file is cut there with no notice.
- **Line range.** Any of `offset` (first line, counted from 1), `limit` (number of lines) or `line_numbers: true` (each line prefixed by its number, as `cat -n` does) returns whole lines and one closing status line.

The status line is always the last line of a line-range result:

| Status line | Meaning |
|---|---|
| `[lines 812-818 of 3044]` | those lines were returned; the file has 3044 |
| `[lines 1-2210 of 3044; cut at 256 KiB, continue with offset 2211]` | the size limit was reached at the end of a line; call again with that `offset` |
| `[no lines: the file has 120 lines]` | `offset` is past the end. Not an error |
| `… of more than 900000]` | the file is larger than the 64 MiB that is scanned to count lines |
| `[no lines: line 90000000 is past the first 1073741824 bytes …]` | `offset` was not reached within the first 1 GiB, which is as far as `Read` goes to find a line |

- A result never ends inside a line or inside a character. A single line longer than the size limit is returned cut between two characters, with its own note (`[line 3 cut at 262144 bytes of 1048576]`).
- Line endings are returned as they are in the file.
- A binary file (a zero byte in its first 8 KiB) is refused in line mode and read as before without it.
- A program reading the result should pass `line_numbers: true`: every line of the file then starts with its number and the status line does not.
- `Read` refuses an argument it does not declare, naming it. Before v1.113 an unknown argument, a misspelt `offset` included, was dropped and the whole file returned.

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

### The `Git` tool

`Git` works on a git repository inside a volume an agent is bound to, through go-git in the loomcycle process: no `git` program runs on the host, so nothing a repository's configuration names (hooks, `core.fsmonitor`, filter drivers, credential helpers) ever executes.

That protection ends at loomcycle. A repository an agent could write may hold hooks or configuration it planted in `.git`, and a host `git` that later runs on that volume (a person's shell, a CI job) executes them. Run a host `git` on such a repository only with hooks and repository configuration disabled, or on a fresh clone of what was pushed.

- **Ops.** Read: `status`, `log`, `show`, `diff`, `blame`, `grep` (over a commit's tree), `branch_list`, `tag_list`, `remote_list`, `notes_list`, `submodule_list`, `merge_base`, `rev_parse`. Change (rw volume): `init`, `add`, `rm`, `mv`, `restore`, `reset`, `commit`, `checkout` (with `sparse` for a sparse checkout), `branch_create`, `branch_delete`, `tag_create`, `tag_delete`, `remote_add`, `remote_remove`, `remote_set_url` (https URLs only; the host is checked at use), `merge` (fast-forward only), `clean`. Network: `clone`, `fetch`, `pull` (fast-forward only), `push` (tags with `tags: true`), `ls_remote`, `submodule_update`. Cherry-pick, rebase, revert, stash and non-fast-forward merges are not available (go-git v5 has no three-way merge). `commit` with `all` stages modified and deleted tracked files, as `git commit -a`; add `untracked: true` (only with `all`) to stage new files too, as `git add -A`, leaving out what a `.gitignore` at any depth or `.git/info/exclude` ignores; a symlink is committed as a link, and the repository's file and byte limits bound the new files. The `Git` help topic lists every argument.
- **Confinement.** The worktree and `.git` are read and written through the same `os.Root` walk as `Write`, one verified component at a time, so a symlink swapped into a path cannot carry a write out of the volume. No path from a tree or the index is ever written inside a `.git`.
- **Network.** Off unless `LOOMCYCLE_GIT_SOURCE_HOSTS` lists hosts (shared with git-source volumes, with their byte, object, time and concurrency limits). An agent needs `git_remote: [fetch]` for clone, fetch, pull, ls_remote and submodule_update, and `git_remote: [fetch, push]` plus a host in `LOOMCYCLE_GIT_PUSH_HOSTS` to push (one push may send at most 100 MiB). `git_remote` narrows for sub-agents and cannot be set per run. Only `https://` is accepted: the runtime replaces go-git's `file`, `git`, `ssh` and plain-`http` clients with refusing ones. A fetch, pull or push dials the remote's URL as the repository's configuration gives it, `url.<base>.insteadOf` rewrites included, checked against the host list every time, and no redirect is followed.
- **Expansion limits.** A tree can reference one subtree many times, so a few objects can expand to millions of files. Before any checkout, merge, pull, reset or restore moves anything, the target tree is walked against a limit on entries (100000) and on bytes (1 GiB); over either, the op is refused with `source_too_large` and HEAD, the index and the files are as they were. The same walk refuses a tree holding a path into `.git`. Ops on one repository run one at a time.
- **Bounded reads.** `blame` (at most 2000 lines), `grep` (at most 500 matches) and `notes_list` walk history or a whole tree inside the process, so each is held to the expansion limits and to a two-minute deadline; past either it is refused (`source_too_large`, `timeout`).
- **Credentials.** A network op names `credential: "$cred:<name>"` or `"$ghapp:<name>"`. It resolves only when the credential is restricted to URLs covering the repository, is sent as HTTP basic auth to that one host, and is never written into the repository or shown to the model. A push with `$ghapp:` mints a token that may write that one repository's contents, only when the stored App config grants it. See [the credentials guide, "In the Git tool"](CREDENTIALS.md#in-the-git-tool).
- **Signing.** `commit` and `tag_create` take `sign_key`: an `ed25519` crypto key (`CredentialDef op=generate key_type=ed25519`) that the run's `crypto_scopes` reach. The agent's `crypto_scopes` are the gate; it does not also need `Crypto` in its tools. The signature is git's SSH format (`gpg.format=ssh`); the result's `signed_by` is the key's public half as an authorized-keys line, for an allowed-signers file. The key never leaves the runtime, and each signature spends one op of the run's Crypto budget and is audited as `crypto_op` `git_sign`.
- **Submodules.** `submodule_list` reads `.gitmodules` (a relative URL resolves against `origin`); `submodule_update` clones or fetches one submodule at the commit the superproject records, as a repository with its own `.git` in its path. Its URL is repository content, so it is checked like any remote: https, a host in `LOOMCYCLE_GIT_SOURCE_HOSTS`, the agent's `git_remote: [fetch]`, and a named credential must be allowed for the submodule's own URL. Not recursive.
- **Identity and audit.** Commits use `LOOMCYCLE_GIT_AUTHOR_NAME` / `LOOMCYCLE_GIT_AUTHOR_EMAIL` (default: the agent's name at `loomcycle.invalid`) and carry a `Loomcycle-Run:` trailer. Under the yaml `git.author.mode: user` a commit made for a person names the person as author (display name, and a gate-verified address or the fallback address, `<local>@<tenant-label>.users.<domain>` (RFC IF; `<subject>@users.<domain>` with `git.author.tenant_in_address: false`)), keeps that identity as committer and adds a `Loomcycle-Agent:` trailer; a tag's tagger is unchanged (`docs/CONFIGURATION.md`, `git.author`). Every network op writes an audit record (`git_clone`, `git_push`, …), refused attempts included, with the host, repository, refs updated, outcome and the credential's reference, never its value: to the store-backed audit trail when it is on, and to the `LOOMCYCLE_AUDIT_LOG_PATH` file when that is set (`docs/CONFIGURATION.md`, "Audit trail").

Since #2051 (Phase 1) and #2053 (Phase 2) of RFC FB, `/loomcycle/rfcs/git-tool`.

### The `Calc` tool — exact arithmetic

`Calc` evaluates a math expression so an agent does not do arithmetic in its head. Every agent has it by default; `tools: [..., -Calc]` removes it (do that for a single-purpose agent that never calculates: its description and schema cost about 300–330 input tokens per model call). The default is added when a run's tools are resolved and never written into a stored definition, so no content hash changed when it became one. The call is `{expr, vars?, digits?, seed?, format?, from?, to?}`: `expr` is one or more statements (`;` or newlines), the last one's value is the result; `vars` binds data, including tables (a JSON number or a numeric string is exact); `digits` sets the significant digits of an approximate or non-terminating result (default 15); `seed` makes the random functions repeatable; `format` (`json`, `markdown`, `csv`) sets how a table or matrix is written in `text`. It returns `{result, type, exact, fraction?, assigned?, text, shape?, truncated?}`.

- **Exact by default.** Literals are exact fractions (`0.1 + 0.2` is `0.3`), and `+ - * /`, integer powers, rounding and the integer functions keep a result exact. Roots, fractional powers, logarithms, trigonometry and the special functions give a 64-bit float, and `exact` says which the result is.
- **The language.** Power is `^`, `%` is modulo, indexing starts at 1, `.*` `./` `.^` work element by element on lists, `f(x) = …` and `x -> …` define functions (no recursion), `a:b` is a range. Functions: rounding, roots and logarithms, trigonometry, gamma/erf/Bessel, combinatorics, primes and factoring, modular arithmetic, bits and bases, list functions (`map`/`filter`/`reduce`/`sort`/…), random draws, units, statistics, finance and dates.
- **Matrices, distributions, calculus, complex numbers, tables.** A matrix is a list of rows: `*` is the matrix product, `A'` the transpose, with solvers and the LU/QR/Cholesky/eigen/SVD decompositions (computed in floats; large ones share a pool of one slot per core). Probability distributions (normal, t, chi-squared, F, exponential, uniform, binomial, Poisson); `integrate`, `deriv`, `root`, `minimize`, polynomial fits and interpolation, refused with `no_convergence` rather than guessed. Complex literals `2i` (the name `i` stays a variable). Tables from `vars` or `csv(…)`, with columns `t.price`, empty cells, `where`/`groupby`/`pivot`/`join`/`describe`.
- **Data by reference, in a run only.** `from` binds a table read from `volume:<path>`, `memory:<scope>/<key>` or `document:<scope>/<chunk_id>`; `to` writes the result there and returns only its place, format, type, shape and size. The matching tool (`Read`, `Write`, `Memory`, `Document`) must be in the run's effective tools, and its pre-hooks are asked; Calc reaches nothing the agent could not. Outside a run (MCP `calc`, `POST /v1/_calc`, gRPC `Calc`) they are refused.
- **Bounded.** Each call is held to fixed limits — 16 KB of expression, 1 MB of vars, 1,000,000 steps, 2 seconds, 16,384-bit exact numbers, 1,000,000 list elements, 100,000 table cells, 250,000-element matrices, 16 MB and 1,000,000 cells read by reference, 64 KB of output — that no setting raises.
- **Refusals** are `{"error", "detail", "hint", "pos"}` with a category: a malformed expression is `validation` (fix and resend), a domain error or a limit is `business`. `/metrics` counts them in `loomcycle_calc_refusals_total{error}`.
- The language, every function, every error code and every limit are documented for the model in `Context op=help topic=Calc` and its sections (`Calc/language`, `Calc/numbers`, `Calc/elementary`, `Calc/integers`, `Calc/sequences`, `Calc/units`, `Calc/statistics`, `Calc/distributions`, `Calc/calculus`, `Calc/matrices`, `Calc/complex`, `Calc/finance`, `Calc/tables`, `Calc/data`, `Calc/dates`, `Calc/errors`, `Calc/limits`); a test runs every example in them.
- The guide is [CALC.md](CALC.md): the language, each section with examples, matrices, complex numbers, tables, data by reference, the limits and error codes, Calc outside a run (MCP, HTTP, gRPC, the TS and Python clients), and when to remove Calc from an agent. Recipes by task (tax, shares, loans, deadlines, checking totals) are the help topic `calculations`.

### The `Media` tool — generated pictures

`Media` makes pictures and vector drawings from a prompt, and turns an SVG into a Lottie animation. It works with the models the operator put in the `media:` block ([CONFIGURATION.md §9r](configuration/generated-media.md#9r-generated-media--pictures-media)). It exists only on a deployment with that block, and an agent has it only when its `tools:` lists it. It spends money or machine time, so it is never a default.

- **`op=profiles`** lists the profiles the agent may use, with their sizes, options, licence and rough cost, the limits it works under and what is left of them. It costs nothing.
- **`op=generate`** makes 1 to 4 pictures: `prompt`, a `profile` (or `makes: picture` or `makes: vector` for the default one), and optionally `aspect`, `size`, `count`, `transparent`, `references`, `seed`, `alt`, `to`, `to_model`, `dry_run`.
- **The files.** Each picture is typed by its bytes, has its metadata removed and is kept in the run's inbox under `generated/`. The answer carries references, not bytes; `to_model: true` also shows the pictures to a model that can see. The inbox goes with the run, so `to` copies a picture to a `volume` (never over an existing file) or onto a `document` chunk. The place is checked before anything is spent.
- **Vector drawings** (`makes: vector`) come back as SVG. The runtime rebuilds each from an allowlist of what draws and reports in `left_out` what it dropped. They take no `size`, `transparent` or `to_model`.
- **`op=animate`** turns an SVG drawing into a Lottie file. The agent names the drawing (`svg`: a reference or the SVG itself), `duration_ms` and `tracks`: which element, by its `id`, moves how (`opacity`, `x`, `y`, `scale`, `rotate`, `draw`, `fill`, `stroke`), with an `ease` or up to 32 `keyframes`. The runtime compiles the file, so no model writes Lottie JSON. It calls no model, costs nothing and counts against no limit. The drawing may hold groups, shapes, paths, plain colours and gradients; text, `use`, masks, clip paths and patterns are refused by name. The result has no expressions, scripts or pictures, and is at most 2 MiB. Its record names the drawing and keeps its licence.
- **An existing file onto a chunk.** `Document op=set_asset` takes `from_file` (a volume or inbox reference) in place of `data`. With it an agent makes several pictures, looks at them and keeps the best one.
- **The record.** The runtime keeps what made each picture: the profile, model, prompt, seed and cost. `File op=stat` returns it, and it follows the picture onto a chunk as `generated` in `get_asset` and `get_chunk`. An agent cannot write it. Erasing a person clears the prompt and whose request it was.
- **Refusals** carry a code. Before spending: `profile_not_allowed`, `media_run_cap`, `media_month_limit`, `token_limit_exceeded`, `operator_key_restricted`. From the engine: `generation_refused` (its content rules), `generation_failed` (nothing made or counted), `generation_unknown` (no answer in time; it is counted, because it may have been billed).
- **References** (`references`) are read with the run's own rights and sent to the profile's provider. The operator sets how many a profile takes; the default is none.
- **Workspace programs** may call it with `Media/generate` in their grant, which also needs a model budget, or `Media/animate`, which does not. Reading a file for it needs `Read` or a `File` op that reads contents, `to` a volume needs `File/keep`, and `to` a document needs `Document/set_asset` in that scope.
- Colours belong in the prompt as words: the tool has no palette argument, because the tried models may draw colour codes into the picture.
- The model's own guide is `Context op=help topic=Media`, with `Media/profiles`, `Media/generate` and `Media/animate`.

### The `Identity` tool — the tenant directory

`Identity` answers what an agent may learn about the OTHER people and groups of its tenant. Self-knowledge stays in `Context` (`op=self`'s `identity` block, `op=can`, `op=reach`), keyed only by the run's own identity; here a subject or group the model names becomes a store read, so it is a separate tool with its own grant, and a rule can deny `invoke tool:Identity` without touching introspection. It never writes: there is no op that changes a person, a group or a binding.

- **Three locks.** Holding the tool opens *public* information: a person's display name, the names they declared and the **Public** section of their User Profile (`profile`; subject and display name in `users`). `read principal:user|group` opens *authority*: status and groups (`user`, and on `users` rows), a group's members (`group`, `users group=`), `can` and `explain` for another person. `manage principal:user` opens `held` (what the deployment holds for a person — chats, memory rows, documents, budget, usage; the aggregation the MCP `directory op=inspect` used to give) and `access_mode`.
- **Guests** (RFC IP). A user of another tenant admitted to this one carries `guest: {home_tenant, home_subject, expires_at?, ended_at?}` in `user`, in the `users` rows the caller may read, and in `whoami` (so in `Context op=self`'s `identity` block too). It is read under the second lock, like the status.
- **Rollout modes.** In `compat` and `shadow` the second and third locks fall back to the class of the person the run acts for: a tenant operator (or admin) reads anyone, a member reads only themselves and the groups they are in, without the other members. In `enforce` the rules decide, with one rule of reading: the built-in baselines' own allows (the member baseline allows `read principal:user:*` so the operator routes are reachable at the type level, and those confine a member to itself) are not a directory grant — bind a list you write (`{"effect":"allow","actions":["read"],"resources":["principal:user:*","principal:group:*"]}` to a group) to open the directory to members. A deny always refuses.
- **Isolated users.** An isolated user (`access_mode: isolated`, a `substrate:user` token) is sandboxed to their own scope and is usually one of many separate customers of a tenant, so they do not browse it: for them even `profile` and the rows of `users` need the grant to read principals, and without one they see only themselves.
- **No oracle.** A person the caller may not look up reads as `identity_not_found`, exactly like a missing one; the audit record tells the two apart. `can` / `explain` about another person are refused (as not found) for any question the caller could not answer yes to for itself, so the directory never says who can do what the caller cannot. `explain` shows a list's rules only to a caller who may `read def:acl/<name>`; to anyone else a trace is `{acl, rule, effect}`.
- **The Public section.** The User Profile template has a `## Public` section whose guidance is an HTML comment, so an unedited profile publishes nothing; a new profile starts it with the user row's display name. `profile` returns that section (comments removed, at most 4 KiB) and the `@name` / `@alias` bullets of the Identity section, never the rest of the document. Reading it is an internal read of one fixed path in the person's own scope; it never provisions a missing profile. `{{memory:user_info}}` composition is unchanged.
- **Bounds.** `users` and `groups` page at most 200 rows (default 50) with an opaque `next_cursor`; `can` takes at most 32 questions. A subject id is checked for shape (non-empty, at most 256 bytes, no control characters) and a group name against the group-name grammar before any store read.
- **Sub-agents.** The directory is read with the originating person's compiled set (the run policy's), so a child sees no more than its root.
- **Audit.** Every lookup of ANOTHER person or of a group is recorded as `identity_lookup` (`identity_op`, `identity_outcome` = `ok` / `refused` / `not_found`, `identity_run_id`, `identity_agent`, the target in `target_subject` or `target_name`) in the audit trail: the store-backed chain when it is on, and the `LOOMCYCLE_AUDIT_LOG_PATH` file when that is set. Looking yourself up is not recorded, and with neither sink nothing is.
- **Over MCP** the same tool is the `identity` meta-tool (see [MCP_SERVER.md](MCP_SERVER.md)).

### The `Surface` tool — FluidUI surfaces

`Surface` (RFC HM) shows the run's user a page the runtime draws from a UI tree the agent sends, and changes it while the person uses it: `open` (on a workspace of the agent's own run, optionally with the first tree), `render` (replace the tree), `patch` (change it), `state` (what the person's bound inputs hold) and `close`. Always registered; every call is refused until the operator turns on `workspace.surface.enabled` (with `workspace.link.enabled` and `workspace.expose.enabled`) and the agent holds `Surface` in `tools` and a `workspace` grant with `surface: true`, `link: true` and `expose: true` (and `open: true` for the workspace). What the person does reaches the run on `@<workspace>/events` (waking) and `@<workspace>/input`, published by the core as the person's; the core checks every command against catalog v1 and the tree bounds, and every event against the tree. The FluidUI guide ([FLUIDUI.md](FLUIDUI.md)) and help topic `Surface` are the reference.

On a shared surface (RFC IH) the owning agent also has `share` and `unshare` (members, and runs as agent members), `persist` and `adopt` (a surface that outlives its run), `state` with `with_members` (members and who has the page open: `people`, `present`, `last_seen`) and `snapshot` with `as` (what one person sees). An agent with `workspace.surface_join` acts on a surface another run opened, as an agent member, never as a person: `state`, `act` and `await` with `surface` (the exposure id) instead of `workspace`, at no more than its user's role; its events reach the owning agent with `publisher_kind: "agent"` and `acting_for`, and `await` ends only on a change in what it sees (`after_view`, at most 4 waits at once a run) (help topics `Surface/act`, `Surface/await`).

### Tools a workspace program calls — the app grant and `Llm` (RFC IO)

A program running in a workspace calls these tools as the run that owns the workspace, through its app address (`POST $LOOMCYCLE_API_URL/v1/call` with `{"tool", "input"}`), when the agent's `workspace.app` grant names them (RFC IO; [WORKSPACES.md](WORKSPACES.md#a-workspace-program-calls-loomcycle), [CONFIGURATION.md](configuration/workspace-workers.md#workspace-programs-calling-loomcycle-workspaceapp-rfc-io)). The input is the one a model's call of the tool takes. A grant lists each tool with the exact names a program may call: an op, `call` for a tool with no ops, or a qualified name `op:qualifier` that one argument turns a call into. Every name is in one of five classes:

| Class | What it is | Names |
|---|---|---|
| **A** — allowed | Reads, and writes that only add. Granted by name. | Read, Grep, Glob, Recall, Calc: `call`. Identity: `profile`, `user`, `users`, `group`, `groups`, `can`, `explain`, `held`, `whoami`. Context: `self`. Path: `resolve`, `ls`, `stat`. File: `stat`, `ls`, `checkout`, `copy`, `keep`, `render`, `unpack`, `import`, `extract` (with OCR off). Memory: `get`, `list`, `search`, `recall`, `placement`, `sql_query`, `add` (with `infer` false). Document: every read op (`get_document`, `search`, `export_md`, `query_chunks`, `history`, …), and `create_document`, `create_chunk`, `remember`, `propose_statement`, `propose_entity`, `propose_subject`, `link_chunks`, `add_tags`, `import_md`, `import_canvas`, `lease`, `release`, `find_duplicates:propose`, `resolve_anchor:create_placeholder`. |
| **D** — destructive | Removes or overwrites. Granted only by its exact name, never implied by another. | Path: `mkdir`, `mv`, `rm`. File: `rm`, `clear`, `commit`, `copy:overwrite`, `keep:overwrite`, `render:overwrite`, `unpack:overwrite`, `extract:overwrite`, `import:reimport`, `import:path`. Memory: `set`, `incr`, `merge`, `append_dedupe`, `bounded_list`, `supersede`, `restore`, `delete`, `sql_exec`, `define` (DDL through `sql_exec`). Document: `upsert_chunk`, `set_annotation`, `define_type`, `update_chunk`, `supersede_chunk`, `move_chunk`, `reorder_chunk`, `set_path`, `set_asset`, `unlink_chunks`, `remove_tags`, `delete_annotation`, `copy_documents`, `move_documents`, `move_documents:dangling`, `delete_document`, `delete_chunk`, `create_document:path`, `import_md:path`, `import_canvas:path`, `import_md:reimport`. Calc: `call:to`. |
| **M** — model call | Calls a model, so the grant needs a `model_budget`. `transcribe:overwrite` and `classify:propose` also overwrite or remove, so like class D they are granted only by their exact name. | Decision: `call`. File: `extract:ocr`, `transcribe`, `transcribe:overwrite`. Memory: `add:infer`. Document: `classify`, `classify:propose`. Llm: `chat`. |
| **F** — forbidden | Refused `app_op_forbidden` whatever a grant says. | Agent, Evaluation, Interruption, Channel, Workspace, Surface, HTTP, WebFetch, WebSearch, Git, Crypto, Webhook and every `*Def` tool. File: `download`, `upload`. Memory: `cursor_get`, `cursor_scan`, `cursor_lease`, `cursor_advance`, `cursor_release`, `pending_drain`, `pending_ack`. Context: `compact`, `wait`. Document: `restore_document`, `take_release`, `delete_release`, `mark_source`, `import_scheme`, `judge_fact`, `accept_statement`, `reject_statement`, `judge_statements`, `maintain_statement`, `ontology_signals`, `node_stats`, `cluster`, `cluster_edit`, `accept_classification`, `set_remote`, `sync`, `diff_remote`, `list_bindings`, `get_binding`, `unbind`, `list_conflicts`, `resolve_conflict`. |
| **U** — unsupported | Refused `app_tool_unsupported` until an amendment adds it. | Write, Edit, NotebookEdit, Skill, History; every MCP, A2A, client and LocalAPI tool. Memory: `sql_begin`, `sql_commit`, `sql_rollback`. Context: every op but `self`, `compact` and `wait`. |

- **How a call is named.** From its input: the op, or for each argument that changes what the call does, the qualified name (`keep` with `overwrite: true` is `keep:overwrite`; `create_document` with `path` is `create_document:path`; a `sql_exec` statement that is `CREATE`, `ALTER`, `DROP`, `TRUNCATE`, `COMMENT`, `GRANT` or `REVOKE` is `define`). A call that implies several names needs every one. A plain `extract` runs with `ocr: never` whatever the agent's own setting; an `extract` of a recording runs speech-to-text and needs `transcribe`. Without a path, a document a program makes may only take a free default name (`path_taken`).
- **Scopes.** A `scope` a program names must be in the grant's `scopes`; a `workspace:` reference may name only the program's own workspace (`app_workspace_not_bound`); Calc's `from` references, and the Document calls File `import` and `commit` make, are checked against the grant where they are made. A Document op that changes content is refused on the tenant ontology's documents.
- **The `Llm` synthetic tool.** `Llm` is not a builtin tool: no agent holds it, no model sees it, and it is answered by the app path alone, so a grant may name `Llm: [chat]` without the agent holding anything. Its input: `messages` (1 to 256 turns, role `system`, `user` or `assistant`, content non-empty), `max_tokens` (1 to 32768; 4096 when left out), `temperature` (0 to 2, held to each target provider's range) and `output_format` (`{type: "json_schema", name?, schema}`, the schema at most 16 KiB); `op` is `chat` or absent, and any other key is refused `app_input_invalid`. It is one completion with no tools, on the run's own provider and model (no model, tier or alias can be named), falling back down the run's provider cascade as the run's turns do, each target held to the operator-key restriction and the run's model access rules (no vision gate: the messages are text only), and each attempt charged to the binding's `model_budget`. It answers `{provider, model, text, stop_reason, usage}`; `app_model_unavailable` when the run has no model to call.

### Files tools return — the run inbox and the `File` tool

A tool call is text, so a file cannot reach a model as one: base64 is too long to hold, too easy to corrupt, and unreadable anyway. When a tool returns a file, loomcycle keeps it as a file in the run's **inbox** and the model gets one line in its place:

```
[file: volume:inbox:documents/board-papers.pdf · application/pdf · 1.8 MiB · sha256:3f9a1c2b4d5e… · from mcp:ms365/get-attachment]
```

The reference is relative to the volume root, as every file tool's path is: Read opens it as `volume: "inbox"`, `path: "documents/board-papers.pdf"`, and Crypto's `from`/`to` take it as written. A file that cannot be kept gives `[file not kept: <why> · …]`; its bytes never reach the model either way.

- **The inbox.** An ephemeral volume of the run tree named `inbox`, made on the first capture under the operator's `dynamic_root` volume. A one-shot run's is deleted with the tree (with the crash sweeper as a backstop). A top-level **interactive** run's inbox is its chat's: `<dynamic_root>/_ephemeral/session/<session_id>/inbox/`, kept when the run ends (completed, cancelled, the idle timeout), attached by the run that continues the session so earlier refs stay valid, and removed when the session is deleted or erased, or once the chat has had no run for `LOOMCYCLE_FILE_SESSION_INBOX_TTL` (default `7d`) ([CONFIGURATION.md](configuration/run-inbox.md#a-chats-inbox)). Folders: `documents/`, `images/`, `web/<host>/`, `extracted/`, `unpacked/`. Sub-agents see it; one given the tree's volumes read-only can still have its tool results kept (those writes are the runtime's) but cannot remove anything. The name `inbox` is reserved: `VolumeDef` refuses it, and a tenant volume or a configured volume already named `inbox` refuses every capture rather than being shadowed. **Without a `dynamic_root` volume nothing is kept**: every file becomes a refusal line.
- **What is captured.**
  - MCP results: `image`, `audio` and `resource` blob blocks, always. A `resource` with text is kept as text, a `resource_link` is shown as one line.
  - Base64 inside an MCP text block, only for a server with `binary_results: capture` (yaml `mcp_servers.<name>` or `MCPServerDef`; default `passthrough`). Long strings (4096 characters or more, or the server's `binary_results_min_bytes`, at least 128) that decode to a recognisable file or to readable text are replaced by the stub. Opaque tokens are left alone, and the rest of the block is byte-identical. Both settings are part of the def's content hash.
  - HTTP and WebFetch responses whose body is binary (by Content-Type, then a sniff, then the URL extension). The text path is unchanged.
  - WebFetch with `assets: true`: the page's images and its links to PDFs, images and Office files, under the page's own host policy and WebFetch's hooks, at most `assets_max` (default 20, ceiling 100).
- **Names.** Only the last segment of the producer's name, %-unescaped, Cyrillic transliterated (`Протокол засідання №3.pdf` → `Protokol-zasidannya-3.pdf`), reduced to `[A-Za-z0-9._-]`, de-duplicated with a numeric suffix. A file an MCP result does not name takes its name from the call's `fileName` / `filename` / `file_name` / `name` / `path` argument (last segment, case ignored) before the tool's name, so a `download-bytes` result is named after the file it fetched. Each capture emits a `file_captured` event (SSE, transcript, gRPC `Event.file`, the TS and Python clients, and one line in the Web UI's run views, with a download button) with the ref, type, size, sha256 and origin, never the bytes or a URL's query. A `download`'s record keeps its URL as scheme, host and path, with `?…` in place of any query and no fragment.
- **A person's file.** The run's owner (or an admin) can put a file of their own into the inbox with `PUT /v1/runs/{run_id}/inbox/{name}` (gRPC `PutInboxFile`; TS `putInboxFile`, Python `put_inbox_file`), as a chat bridge does with an attachment ([CONFIGURATION.md](configuration/run-inbox.md#putting-a-file-into-a-runs-inbox)). Its record says `origin: client` with `uploaded_by` and `uploaded_at`, which `stat` returns. It is the person's upload, not verified data, and the `File` tool's help tells the agent so.
- **Caps.** `LOOMCYCLE_FILE_MAX_BYTES` (64 MiB, one file), `LOOMCYCLE_FILE_INBOX_MAX_BYTES` (1 GiB, the tree's inbox, or the chat's for an interactive run; a resumed tree or a continued chat counts what it already holds), `LOOMCYCLE_FILE_SESSION_INBOX_TTL` (7d, how long a chat's inbox outlives its last run), `LOOMCYCLE_FILE_CLIENT_PUT_MAX_BYTES` (20 MiB, one file a run's owner puts; never above the per-file cap), `LOOMCYCLE_MCP_MAX_FRAME_BYTES` (16 MiB, one MCP response: a stdio line or an HTTP body). A bad value refuses the boot.

**The `File` tool** (granted by name) handles these files without their bytes passing through the model:

| op | What it does |
|---|---|
| `stat` | size, type, sha256, origin of one file (the capture record, while the bytes still hash to it; otherwise origin `unknown`); for a picture `extract` found, the PDF `page` or PPTX `slide` it was on; for a file the person put (`origin: client`), `uploaded_by` and `uploaded_at` |
| `ls` | the inbox (default) or a folder of a bound volume or of a workspace |
| `copy` | copy a file or a folder between the inbox, a volume and a workspace of the run (`from`, `to`, `overwrite`): streamed, never through the model; a folder is listed first and copied all or nothing, refused whole over `workspace.copy.max_files` / `max_bytes`, the per-file limit or the inbox's budget; links and special files skipped and named; two workspaces on one worker are copied by that worker |
| `keep` | copy an inbox file into a read-write volume (the inbox dies with the run, or with an interactive chat once it is deleted or idle past its TTL); never over an existing file unless `overwrite` |
| `rm`, `clear` | delete one inbox file, or empty the inbox or one folder of it; in a workspace, remove a file or folder, or empty a folder (`path`), never the workspace's root |
| `download` | GET a URL into the inbox, a volume or a workspace (streamed into it; its disk quota applies, over it nothing is kept), under the HTTP tool's host policy (redirects same host only); credential headers refused |
| `upload` | PUT/POST a file (in the inbox, a volume or a workspace — a workspace's file is read in ranged gets from its worker, never copied to the core) to a URL, whole or in ranges for an upload session (`Content-Range` chunks of 320 KiB multiples, following `nextExpectedRanges`) |
| `unpack` | copy a ZIP or RAR archive's files into `unpacked/<archive>/` in the inbox, or with `to` a read-write volume folder (or, for an archive in a workspace, a folder of a workspace, all or nothing, unpacked on that workspace's worker), its folders kept; by default only the formats `extract` reads plus nested archives (written, never opened), `all` for every file, `dry_run` to list without writing; nothing is extracted |
| `extract` | turn DOCX, Word 97–2003 DOC, ODT, XLSX, PPTX, PDF, HTML, EPUB, FB2, MOBI and AZW3, PalmDOC, CHM, RTF, DjVu (its text layer), CSV/TSV, VTT/SRT captions, text or an image into Markdown in `extracted/`, pictures kept as files, plus a fenced excerpt and, for a book, its `metadata` (title, authors, language, year, publisher, identifiers, series); with OCR, scanned pages and images are read by a vision model (`ocr`, `language`, `dry_run`); `structure: {infer_headings: true}` recovers headings a DOCX, DOC, HTML or EPUB file marks only by formatting; a recording is handed to `transcribe`; a file in a workspace is extracted on that workspace's worker, with `to` into a folder of a workspace (no excerpt) |
| `transcribe` | turn an audio or video recording into a timed Markdown transcript in `extracted/` with the speech-to-text model (`language`, `vocabulary`, `diarize`, `timestamps`, `to`, `dry_run`); a recording in a workspace is converted on its worker and only the audio reaches the runtime, which calls the model, the transcript going into a workspace with `to` |
| `import` | build a Document from such Markdown (in a workspace too: provenance `captured_from: workspace:<name>`, `workspace_id`, `run_id`, tag `source/workspace`, and pictures it links to by a relative path inside that workspace attached, at most 64), the pictures `extract` wrote attached as image chunks, recording where it came from (`source`); `headings` adds sections by line number to a file whose structure is only in its numbering, drops headings it already has (a PDF's `## Page N`), or re-levels them |
| `render` | the reverse of `import`: write a Document you may read (`document` or `doc_path`), or a Markdown or HTML file (`path`; a Markdown file's pictures only those `extract` wrote, as `import` follows them), as a file to send — `pdf`, `docx`, `odt`, `epub`, `html` or `md` — into `rendered/` or, with `to`, a read-write volume or a workspace (`chunk`, `toc`, `title_page`, `page_size`, `language`, `provenance`); see [DOCUMENTS.md](DOCUMENTS.md#getting-a-file-out--pdf-word-html-markdown-rfc-gr) |
| `checkout` | write the Documents you may read under a Path folder (`under_path`) or named by id (`documents`), in a `scope`, into a new workspace folder (`to`) as Markdown files laid out as the Path tree is, in `export_md`'s round-trip form of the parts in force, with a manifest `.loom/checkout.json` (document id, a content fingerprint as the revision, the file's sha256); written all or nothing; bounded by `workspace.checkout.max_documents` / `max_bytes`, what passes them listed in `left_out` (RFC GW P7) |
| `commit` | bring a checkout's folder back (`from`): `dry_run` (default **true**) reports each file unchanged, changed (lines added and removed), new, missing, conflict or ignored; `dry_run: false` imports each changed file as a new edition (`import_md` `reimport`: unchanged parts keep their ids) and each new `.md` file as a new document at the Path its place maps to, never deletes, and refuses and lists a conflict (the document changed in the store, is no longer named at the file's path, or a new file's path is taken) while the rest go through; the file's loom metadata is dropped and the text neutralised; provenance names the workspace, the run and the checkout; the runtime commits by its own record of the checkout, never the workspace's manifest (a changed manifest, or a checkout taken before a restart, is refused whole), and a checkout of named `documents` takes no new file; the manifest and the record are updated for what was committed |

- **Grants.** The inbox needs only `File`. Any other volume is reached with the run's own grants, as Crypto's references are: `keep`, `download` and `unpack` into a volume need `Write`, reading another volume needs `Read`, and that tool's pre-hooks judge the call on the final path. `download` and `upload` need `HTTP` and pass HTTP's pre-hooks, which see the full URL, the headers and, for an upload, `{from, size, sha256}`. `import` needs `Document` and its scope grants; `render` of a document needs `Document` (read is enough), and into a volume `Write`. A workspace reference (`workspace:<name>:<path>`, RFC GW P2; `stat`, `ls`, `copy`, `rm`, `clear`, `import`, `download`'s `to`, `upload`'s `from`, `extract`'s, `transcribe`'s and `unpack`'s `path` and `to`, `render`'s `path` and `to`, and Crypto's `from`/`to` with `via: "Crypto"`) needs the run's `workspace` grant (`read` to read, `write` to write or remove) and `File`, not `Workspace`, `Read` or `Write`; the `Workspace` pre-hooks judge it as `{op: read|write|remove, name, path, via: "File"}` on the final path. `extract`, `unpack`, `transcribe`'s conversion and an HTML `render` of a workspace's file run on that workspace's worker (RFC GW D34; docs/WORKERS.md); the OCR and speech-to-text model calls stay in the runtime, and no provider key reaches a worker. Writes into a workspace count against its disk quota (`workspace.disk_quota_mb`); see [WORKSPACES.md](WORKSPACES.md#moving-files). Only the run that opened the workspace reaches it, or a run it shared it with (`workspace:<name>@<agent id>:<path>`; a write needs a `read_write` share); the MCP `file` tool refuses one. `checkout` needs `Document` (the scope's read grants, its Document hooks judging each document as `export_md`) and the workspace grant `write`; `commit` needs `Document` (the scope's write grants; its hooks judge every Document call it makes — the comparison's exports and path lookup, each `import_md`, its `add_tags` and re-export), the workspace grant `read`, and `write` for a real commit; the `Workspace` hooks judge each file; one hook refusal refuses the whole call before anything is written; see [WORKSPACES.md](WORKSPACES.md#documents-as-a-working-tree).
- **A `url` is checked for copying slips.** A quote, a space, `<`, `>`, a backslash, a backtick or a control character in `download`'s or `upload`'s `url` is refused before any request, naming the character and its position, never the URL. Most often it is the closing quote of the JSON string the URL was copied from (an upload session's `uploadUrl`), which a server would otherwise answer with a misleading error such as SharePoint's 401 "invalid signature". Nothing was sent, so the same URL still works.
- **Pre-authenticated URLs are credentials.** Results, errors and records show a URL's query as `?…`. Its credential parts (each query value and any user information of 8 bytes or more) are registered with the server's redactor, at most 32 per run tree, so a transcript that repeats them is masked. The redactor is process-wide, which is why short values are not registered.
- **Unpacking archives** (`unpack`, RFC GV). An archive is recognised by its bytes; ZIP and RAR 4 and 5 are read, through `archive/zip` and the pure-Go `rardecode`, and 7z, tar, gzip and the rest are refused.
  - **Names:** each folder and file name is sanitised as an inbox name is, at most 8 levels deep. An absolute path, a `..`, a hidden name, a symlink, a device or an encrypted ZIP entry is skipped with its reason. Nothing is overwritten (`-2`, `-3`, …).
  - **Records:** each file written into the inbox gets a capture record with origin `unpack:<archive>#<entry>`, which `stat`, `extract` and `import` report.
  - **Bounds**, counted as bytes are inflated and never taken from the archive's own sizes:
    - 10,000 entries listed and 2,000 files written;
    - each file at most the per-file cap;
    - 1 GiB inflated in all, and never past the inbox's free space;
    - an expansion ratio of 100 past an entry's first MiB;
    - a ZIP directory over 100,000 records, or a RAR dictionary over 64 MiB, is refused.

    A solid RAR's skipped entries still count, since they are decompressed in order.
  - **Stops:** a bound reached while inflating stops the call; what was written stays, and `stopped` names the bound.
  - **Refused:** an encrypted, header-encrypted or multi-volume RAR is refused whole.
  - **`dry_run`** answers `would_write` instead of `written`.
- **Extraction** is pure Go. It runs in conversion workers (RFC GO): child processes of the binary under `conversion.mode: local`, the default on every OS, or worker containers under `remote`, so a file that exhausts memory kills a worker rather than the runtime; `inprocess`, only ever the operator's explicit choice, keeps it in the runtime ([CONFIGURATION.md §9n](configuration/conversion-workers.md#9n-conversion-workers-conversion)). Zip formats go through one bounded reader: entry count, declared and actual total size, a per-entry ratio, and no entry name ever used as a path. XML is parsed strictly with no DTD entities, capped on elements, depth and text. A sheet, Word, slide or HTML table stops at 16 MiB of Markdown and 200,000 cells, with rows past 200 columns cut (an ODT table at 16 MiB and 64 columns), all of a document's sheet, Word, slide or HTML tables together at 32 MiB (an ODT document's tables are held by the 32 MiB output limit), a sheet's cell at 32 KiB, and `max_rows` at 10 000; a sheet is written a row at a time, so a cell repeated thousands of times (one shared string named by every cell) cannot grow it past those bounds. Those bounds are per file. With workers, extractions at once are bounded by the workers' slots, and one past them waits for a slot up to `conversion.queue_wait_s` (60 s) before it is answered that the server is busy; a file that crashed a worker is refused for `conversion.quarantine_ttl_s`. In process, the runtime runs at most `LOOMCYCLE_EXTRACT_CONCURRENCY` extractions at once (default: its processor count), shared by every run and by the off-run `file` tools, with the same 60 s wait. A tool call that panics — in an extractor or any other tool — is answered as a failed call (`tool_panicked`, with a reference the server log carries alongside the stack; a panic around the tool, such as in a hook, says the call's outcome is unknown) and counted in `loomcycle_tool_panics_total{tool}`, labelled by the tool's name when it is one the run has and `mcp` or `other` otherwise; the run goes on. Document text is escaped so it cannot become Markdown structure. The excerpt returned to the model is at most 30 000 characters, fenced as untrusted (`<file_content …>`), so the text cannot close its own fence. `yield_chars_per_page` is reported where pages are known: a near-zero yield marks a scan, the trigger for OCR. **Captions** (WebVTT, SRT) become the same timed sections a transcript has, with `<v Speaker>` voice tags as speaker labels, and need no engine: a Teams meeting that was transcribed is read this way. Cues are joined in linear time, a paragraph ends at about 4 KB or 256 cues.
- **Headings marked by formatting** (`extract` parameter `structure: {infer_headings: true}`, DOCX, DOC, HTML and EPUB; off by default, and with it off the output is unchanged). A document whose editor marks section titles with a bold, larger or coloured line instead of a heading style extracts as one flat section. With the option on, a paragraph becomes a heading when it is one line of at most 120 characters, does not end with `.`, `,` or `;`, is not in a list or table, and is wholly bold, or at least 1.15 times the body's median size, or coloured differently from the body and also bold or larger. Real headings keep their level; inferred ones take levels by size, larger first, below the shallowest real heading, and bold lines at body size are the deepest. The pass also drops a picture used three or more times (decoration), collapses tabs and non-breaking spaces and drops empty paragraphs. The result reports `inferred_headings` and `dropped_decorative_images`; on another format the option is a note, not an error. Importing that extract records `provenance.structured: {headings, by: "extract:infer_headings"}` while the extract still hashes to what `extract` wrote (an edited extract claims nothing); with `headings` entries as well, `by` is `extract:infer_headings+<run id>`.
- **Text and HTML encodings.** A text file or HTML page that names no encoding and is not UTF-8 is decoded, not refused: a UTF-16 byte order mark is honoured; Cyrillic text in windows-1251, KOI8-R or DOS CP866 is recognised by its words (runs of varied lower-case letters, not outnumbered by English words); text whose 8-bit bytes are mostly box drawing is read as DOS CP437; anything else is read as windows-1252. `notes` names the code page used. An HTML page's `<meta>` charset is honoured when it is one of the FB2 list, and a page naming another encoding is refused by name. A text file holding a NUL or many control characters is refused as not text. A conversion worker never sends text that is not UTF-8, so such a file cannot pass for one that kills its worker.
- **EPUB** (2 and 3, RFC GV). The package is read through the same bounded zip reader: `container.xml`, the OPF's metadata, manifest and spine, then each chapter in spine order through the HTML reader, its headings one level below the book title (a chapter with none takes its `nav.xhtml` or `toc.ncx` label); non-linear items come last under Supplementary, footnotes become `[n]` listed under Notes, the cover is written first. A path that leaves the package is skipped; a chapter is read only when the text so far has not reached the output cap, so a cut book never inflates its later chapters. A book whose `encryption.xml` encrypts anything but fonts is refused as DRM. The book's own metadata comes back as `metadata`, every value bounded and untrusted; a description's markup is bounded before it is parsed.
- **FB2** (FictionBook 2, and a `.fb2.zip` holding one book; RFC GV). The file is read as a stream, never as a tree. Its declared encoding may be UTF-8, UTF-16, windows-1250/1251/1252, koi8-r/u, iso-8859-1/2/5 or ibm866; any other is refused by name. The decoded text is counted against three times the 64 MiB file cap, and each text run is capped at 4 MiB while it streams. `title-info` and `publish-info` become `metadata`. Sections become headings; epigraphs and citations become quotes, at most 8 levels deep; poems keep their lines; notes become `[n]` listed under Notes, only those referenced before a cut. Pictures are base64: each one's size is checked before it is decoded (16 MiB each, 64 MiB and 500 in all). A picture whose data comes before its reference is embedded where it is referenced; otherwise the text says `[picture N]` and the picture follows under a final Pictures heading. A zip with more than one entry is an archive and is refused (`unpack` it first). Reading stops at the output cap.
- **RTF** (RFC GV §4.9). Read in pure Go by a bounded tokenizer.
  - **Encodings:** `\ansicpg` code pages 1250, 1251, 1252, 866, KOI8-R/U and Mac Roman. An unlisted one is refused only when a byte actually needs it, so a document written in `\uN` escapes still reads. `\uN` escapes and font charsets are honoured.
  - **Skipped:** ignorable destinations, the font, colour and style tables, headers and footers, field instructions (a field's result is kept), and hidden text.
  - **Kept:** a paragraph with `\outlinelevelN` or in a `heading N` style becomes a heading. Bold and italic, tables (written row by row) and footnotes (`[n]` under Notes) are kept, and `{\info}` becomes `metadata`.
  - **Pictures:** PNG and JPEG are size-checked before decoding (16 MiB each, 64 MiB and 500 in all); WMF and EMF are counted in a note.
  - **Bounds:** 64 MiB for the file, a group depth of 256, and caps on decoded text, a paragraph and a cell. Reading stops at the output cap.
  - A `.doc` file that is really RTF is read as RTF.
- **DOC** (Word 97–2003, `.doc` and `.dot`; RFC GX). Read in pure Go: the OLE2 compound file, then the Word format's own tables.
  - **Container:** the compound file's FAT, DIFAT, mini FAT and directory are each walked with a visited set and a length bound (65,536 entries at most); a stream is at most 64 MiB and no longer than its chain, and is looked up by name in the root storage only. A compound file with no `WordDocument` stream (a spreadsheet, a deck, a mail message) is refused as not a Word document.
  - **Text:** the piece table's pieces are decoded in order, 8-bit (Word's own windows-1252 mapping) or UTF-16; only the main document is body text. Paragraphs, hand line breaks, a field's shown result (its instruction dropped), and footnotes and endnotes as `[n]` listed under Notes, only those referenced before a cut. Pictures and drawn objects are counted in a note.
  - **Structure:** a Heading 1–9 paragraph (its style's built-in identifier, or its outline level) becomes a heading one level below the title; tables come from the cell and row marks, written row by row under the table caps, a nested table flattened into its cell. With `infer_headings`, the paragraphs' bold and size are read to recover headings marked by formatting.
  - **Metadata:** the summary property sets give the title, author, subject and keywords, comments, creation date and company. The title is theirs, else a first Heading 1, else the file name.
  - **Word 6/95:** a simple document is read as text in the code page its language names (1250, 1251 or 1252); one saved with fast save, anything older than Word 6, and an encrypted or obfuscated document are refused by name.
  - **Bounds:** 64 MiB for the file, 100,000 pieces and property pages, 1,000,000 paragraphs, 64 MiB of text decoded per pass however the pieces overlap. Reading stops at the output cap, and no piece past it is read.
- **MOBI, AZW, AZW3, PRC and PalmDOC** (RFC GV §4.4). Read in pure Go from the Palm database's record list.
  - **Text:** each text record is decompressed on its own (PalmDOC LZ77, HUFF/CDIC or none), its trailing entries stripped, and the book read in blocks (at page breaks, or a KF8 book's files) through the HTML reader, its headings one level below the book title. A MOBI 7 book's headings are large bold lines, read back as headings. A file holding a MOBI 7 and a KF8 book is read from its KF8 part, in record order. Text is windows-1252 or UTF-8; a PalmDOC text is plain, a paragraph per block of lines.
  - **Notes and contents:** footnotes become `[n]`, listed under Notes once the text is read (a cut book lists none). In KF8 a note is a link marked `noteref` to a typed note or an `<aside>`, resolved through the book's skeleton and fragment indexes; MOBI 7 keeps no marks, so a note is a superscript link forward to a paragraph whose first content links back to it, and any other link (a cross-reference, a contents entry) stays text. A KF8 file with no heading of its own takes its contents (NCX) label, as an EPUB chapter does.
  - **Pictures:** `recindex` and `kindle:embed` references are read from the picture records (16 MiB each, 64 MiB and 500 in all); fonts and other resources are skipped; a remote picture stays a link.
  - **Metadata:** the EXTH block (author, publisher, description, ISBN, subject, date, ASIN, title, language) becomes `metadata`, else the book's own name.
  - **Bounds:** record offsets must strictly increase inside the file; a text record decompresses into at most 64 KiB; HUFF/CDIC phrases nest at most 32 deep with 4 MiB of expansion per record; a book's text is at most 64 MiB. The KF8 indexes are bounded (256 data records, 5,000 contents entries at most 16 deep, labels of 1 KiB, 65,535 skeleton and fragment entries); an index past a bound is left out with a note, and the book is still read. A note keeps at most 64 KiB, the notes 8 MiB in all. A book with DRM is refused. Reading stops at the output cap, and no record past it is decompressed; `pages` does not apply.
- **CHM** (compiled HTML Help, RFC GX). Read in pure Go: the ITSF header, the directory's listing chunks (walked by their chain, each once), and an LZX decoder written from [MS-PATCH] for the compressed section.
  - **Order:** `#SYSTEM` gives the title, the language, the default topic and the contents file (`.hhc`). Topics are read in contents order, each once, through the HTML reader, their headings one level below the title; a topic with no heading takes its contents name at its depth, and an entry with no page heads the entries under it. Pages not in the contents are not read; with no contents, the default topic comes first and then the pages in directory order.
  - **Encodings:** a page's `<meta>` charset, else UTF-8 when it is valid UTF-8, else windows-1251, KOI8-R or CP866 when the page is Cyrillic text and the file's language is Western or unknown (a Russian help file compiled on English Windows says it is English; no `language` is then reported), else the code page of the file's language (windows-1250/1251/1252). A page in an encoding outside the FB2 list is skipped and named in `notes`. A frame page's fallback text for old browsers is left out.
  - **Pictures:** an `<img>` naming a file of the help file (relative, or `ms-its:`/`mk:@MSITStore:` naming this same file) is read from it (16 MiB each, 64 MiB and 500 in all); any other stays a link and is never fetched.
  - **Metadata:** `title` and `language`.
  - **Bounds:** at most 100,000 directory entries, names of at most 1,024 bytes, a window of 32 KiB to 2 MiB; Huffman tables complete or empty, every match inside the window and what was written since its reset point. A page is decompressed from the reset point before it, never from the start of the file, at most 256 MiB decompressed and 64 MiB of pages per extraction. Reading stops at the output cap, and no page past it is decompressed; `pages` does not apply.
- **DjVu** (RFC GV). The text layer, outline and metadata are read through DjVuLibre on a conversion worker (the `djvu` label), or in process only when the operator sets `transcription.ocr.djvu` (`docs/CONFIGURATION.md` §9h). Each page becomes `## Page N`; `pages` limits which pages are read; a page without text is listed in `low_yield_pages`. An indirect DjVu, or one that includes other files, is refused before any helper runs. With OCR, the thin pages (`auto`) or every page read (`always`) are rendered by DjVuLibre's `ddjvu` as the book is read, one picture per page within the run's reserved page budget, and read by the vision model like a PDF page; the book itself is never sent. Without a renderer (no worker with `djvu_render`), the text layer is read and the result says page OCR is not available here.
- **PDF.** The text layer is read page by page (ToUnicode maps, the standard and Differences encodings, Cyrillic glyph names), runs on one baseline joined left to right. Pictures stored as JPEG or JPEG 2000 are copied byte for byte; other image encodings are counted in a note, not re-encoded (a JPEG 2000 stays a link on import, as Document image chunks take PNG, JPEG, GIF and WebP). A page with little or no text is listed as likely scanned, so a scan returns its page pictures and that note rather than an empty file. Every encrypted PDF is refused, including one with only an owner password. Bounds: 2000 pages, 200 000 characters and 32 MiB of decoded content per page, form XObjects 4 deep, plus the parser's own stream and object limits; a malformed file is an error, never a crash.
- **OCR** (`extract` parameters `ocr`, `language`, `dry_run`). Off unless the operator configures `transcription.ocr` (engine `vision`) **and** the agent's definition opts in with `transcription: {ocr: auto|always}`; the default is `never`.
  - **Mode.** `auto` reads only the PDF or DjVu pages whose text layer holds fewer than `ocr_min_chars_per_page` characters (default 40), so a mixed file has only its scanned pages read; `always` reads every page; `never` reads the text layer only. An image is read whenever the mode is not `never`. The call's `ocr` defaults to the agent's setting, which is also its ceiling (`never` < `auto` < `always`): a call may lower it, never raise it. `language` (ISO 639-1 codes joined by `+`, checked against a closed list) overrides `transcription.ocr.language`.
  - **Engine.** The model is resolved like the run's own: the agent's own `transcription.ocr_model` alias when its definition names one (if that alias stops resolving the call is refused, never moved to the operator's model), else the pinned `transcription.ocr.model` alias, else the tier (`transcription.ocr.tier`, default `middle`), under the run's user tier and, for a run restricted from the operator's key, only to providers its tenant can key. A model that cannot see images is refused before any call. A Claude model (API or Bedrock) gets a page range as one PDF `document` block; that block is sent only on this path, never from a conversation, where a document block is refused. Any other vision model (Ollama) gets one page image per call, rendered by `transcription.ocr.rasterize.command` (run without a shell, scrubbed env, in a scratch folder of the inbox); without it such a model refuses a PDF, naming the setting. A DjVu page is always one rendered page image per call, whatever the model. Images go as they are unless above 1568 px on the long side, then scaled in pure Go; an image whose estimated decode would pass 64 MiB is refused from its header, and decodes run one at a time.
  - **Cutting and caps.** PDFs are cut with pdfcpu into ranges of at most `max_pages_per_call` (and halved again when a range is over the 16 MiB request size). Pages are reserved before each call against two counters: the run's (its agent's `max_pages_per_run`) and the run tree's (the operator's `max_pages_per_run`, shared by sub-agents and resumed runs, so fanning out cannot multiply it); a DjVu's pages are reserved before its extraction starts. A call over either is not made; the pass stops with a JSON error naming the cap (`cap`, `limit`, `used`, `requested`), and the Markdown written so far stays at `ref`. An engine failure stops the pass the same way; its pages are given back only when the engine refused before sending any request, since a call that reached the model may have been billed. `max_tokens` is `max_tokens_per_page` × the pages of the call.
  - **Output.** Each page read becomes `## Page N` and the model's text, in place of that page's text layer and picture (so `import` attaches no picture for it and the describe-images pass has nothing to describe); headings in the text move under the page heading; a DjVu's outline headings that open the page stay above it; an empty answer is `[no text]`. A `<!-- loom: ocr engine=… provider=… model=… pages=… language=… -->` line sits under the title. The result adds `low_yield_pages` and `ocr: {mode, engine, provider, model, pages, pages_sent, units, status, input_tokens, output_tokens, cost, currency}`. The text is untrusted like any extracted text: fenced in the excerpt, neutralised on import.
  - **Cost.** Each model call is a usage-ledger row with `purpose=ocr`, its tokens and its price from the `pricing:` table (counting against token budgets), charged to the run. One `transcription` event per extract reports the source and output refs, engine, provider/model, the pages sent to the model (failed calls that reached it included) and the tokens and cost of the calls made, and `ok`/`partial`/`failed`. `dry_run: true` answers `{pages, page_numbers, units, engine, provider, model, est_tokens, est_input_tokens, est_output_tokens, est_cost, currency}` from the same page count and cutting rule, with no model call, nothing written or reserved, and a `transcription` event marked `dry_run` carrying the estimated cost; a DjVu dry run renders nothing. The estimate assumes about 1 600 input tokens a page and 1 000 output (capped by `max_tokens_per_page`).
- **Speech-to-text** (`transcribe`; `extract` on a recording delegates to it). Off unless the operator configures `transcription.stt` (engine `openai-audio`: a self-hosted whisper server such as speaches or whisper.cpp, OpenAI, or any server with the OpenAI `/v1/audio/transcriptions` shape); an agent may turn it off or lower its minutes. Reads M4A, MP3, WAV, FLAC, OGG/Opus, MP4 and WebM; from a video only the sound is used.
  - **Sending.** A PCM WAV is cut by the runtime into pieces of `chunk_minutes` (default 10), each under 25 MB, each reaching 2 s back so a word across a cut is heard whole; what the overlap repeats is kept once. With `transcription.stt.media.command` (ffmpeg) every other format is converted to a mono WAV first, then cut. The converter and the PDF renderer run as the loomcycle user unless the operator sets `LOOMCYCLE_HELPER_WRAPPER` (for example bwrap) to confine them; ffmpeg always runs with `-nostdin -protocol_whitelist file,pipe` (`docs/CONFIGURATION.md` §9h). Without a converter, a file goes whole only if the engine reads its format, it is under 25 MB and within `max_minutes_per_call`; otherwise it is refused naming the setting, never cut short.
  - **Minutes.** A WAV is measured from its sample frames (a header whose byte rate disagrees with its sample format is refused). Any other file counts at least its size at 8 kbit/s and at least its header's claim, so a lying header can only over-count; the minutes are then reconciled to what the engine reports it heard. Minutes are reserved on the run and the run tree before the first request and given back for pieces never sent; the engine's count is what the ledger records.
  - **Output.** `# <file>`, a `<!-- loom: stt engine=… provider=… model=… minutes=… language=… -->` line, a `## [hh:mm:ss – hh:mm:ss]` section per piece, a passage per engine segment with its start time, and `**Speaker N**` labels where the model separates speakers (numbered per section of a long recording). The excerpt is fenced as untrusted like any extracted text.
  - **Cost.** One ledger row per request, `purpose=stt`, with `audio_seconds` and the `per_minute` price (plus token prices for a token-billed model); one `transcription` event per pass. `dry_run: true` answers the minutes, requests, model and estimated cost with nothing sent.
- **Import** treats the file as untrusted. Only the one-line `![alt](volume:inbox:extracted/…)` pictures `extract` wrote are followed; any other `volume:` reference, raw HTML (all but a bare `<br>`, the line break `extract` writes between a table cell's paragraphs) or loom comment stays text and is counted in `skipped`. The document is tagged `untrusted` and `source/<origin>` (no `source/…` tag for an inbox file changed since capture). Each picture becomes an image chunk under its own sub-heading, with the `page` or `slide` it came from in its fields while the picture still hashes to its capture record. The Document tool's own `import_md` accepts one-line `volume:` image references too, read with the run's own `Read` grant and hooks, lazily, at most 64 per import and 64 MiB in total. A document with no heading is titled after the file.
- **Provenance.** An imported document records where it came from, in one root field, `provenance`:
  - `origin: import`; and, while the file still hashes to its capture record, the original file's `file`, `media_type`, `sha256`, `captured_from` (`mcp:<server>/<tool>`, `download:<host>`, `http`, `webfetch`), `captured_at` and `run_id` — for Markdown `extract` wrote, those of the file it read. A file changed since capture records none of them; for an inbox file the result says so in `provenance_note`.
  - **Headings.** `import`'s `headings` gives a file whose structure is only in its numbering (a PDF export) one section per heading, by line number: `{line, level, as: "heading"}` turns the line into a heading (`lines`, up to 10, joins a wrapped title with one space); `{line, level, as: "marker", title}` puts a one-line title before the line, which stays body text (a numbered пункт); `{line, as: "drop"}` removes a line that is already a heading (a CommonMark ATX heading: up to 3 spaces, 1–6 `#`, then a space, a tab or the line's end), with its line break, so the text either side reads on as one section — a PDF extract's `## Page N` headings, which would otherwise split a пункт at each page break. A drop takes no `level`, `title` or `lines`. `{line, level, as: "level"}` re-levels a line that is already a heading of another level: only its run of `#` changes, its text stays the file's (no `title` or `lines`); a `heading` entry on a line that is already a heading is refused (it would write `### ## X`) — use `level`. Drops, re-levels and additions mix in one call, one entry per line, all line numbers counting over the file as it is. Levels 2–6, entries in increasing line order, at most 10 000, titles up to 300 characters; one bad entry (including a drop of a body line) refuses the whole import. The runtime applies them to the text it reads, never to the file, so the capture record still holds, and `provenance.structured: {headings, relevelled, dropped, by}` records how many heading lines were added or changed (`relevelled` of them only re-levelled), how many lines were dropped (`relevelled` and `dropped` left out when zero) and by which run. Removing the added lines and prefixes, putting back the dropped headings and each re-levelled heading's original `#` run, gives the file's text back. A known limit: a drop does not track code fences, so a `# comment` inside a fenced block counts as a heading line (the PDF extractor escapes `#` in body text, so in an extract only the page headings qualify).
  - An optional link to the source the agent names: `import`'s `source: {url, kind, title, revision, updated_at}` (`kind`: `sharepoint`, `email`, `attachment`, `web`, `skybits`, `git` or `other`, default `other`; `revision` is the source's own version name, at most 64 characters; `updated_at` is RFC 3339), stored as `source_url` / `source_kind` / `source_title` / `source_revision` / `source_updated_at` plus a `source/<kind>` tag. The url must be http(s), at most 2 KiB, without user information; signed query parameters are masked and the fragment dropped. Pass the item's web link (a SharePoint item's `webUrl`, a message's `webLink`), never a download or upload link. A downloaded file with no `source` links to its recorded download URL (`?…` for the query).
  - **Re-import** (`import` with `reimport: true` and the work's `work_key`) refreshes the provenance instead of dropping it: the file, its hash and capture record, `structured`, `revision` and `updated_at` come from the new import, and the kind may change (`other` to `skybits`; the `source/<kind>` tag follows). A `source.url` other than the stored one is refused with `source_mismatch` before anything is written; with none, the stored URL is kept, and a download link is never read as the source. Earlier provenance stays in the document's `history` (`get_version`, `diff`). `Document op=mark_source` records that the source was later removed or trashed.
  - The imported text's memory rows carry origin `import`: a search with `sources=documents` finds them, and they are never returned as facts (a row is a fact when its origin is set and is not `import`).
  - Only the runtime writes `provenance`: every chunk write (create, update, set_asset, upsert, sync, imported Markdown metadata, on every transport) drops a caller's value and keeps the stored one, and `get_document` / `export_md` show it only while the root's text carries the `import` origin. A clean export adds a `> Source: … · File: …` line. Sync between peers and re-importing an export do not carry it over.

**From outside a run — the MCP `file` tool and its HTTP route.** An operator session (Claude Code over `loomcycle mcp`, or any `/v1/_mcp` client) has no inbox of its own, so `file` acts on the inbox of a run it may read, named by `run_id`. It runs the same `File` tool, on that inbox only. Over HTTP the same tool is `POST /v1/runs/{run_id}/file`: the body is the tool's input, `run_id` comes from the path (a body that repeats it must match), and the answer is the op's JSON (200) or a 422 `tool_refused` envelope.

| op | who may |
|---|---|
| `stat`, `ls` | anyone who may read the run (the gate `get_run` uses) |
| `import` | the same; the Document goes into the **caller's** own scopes |
| `extract`, `unpack`, `rm`, `clear` | the run's owner (the principal whose subject and tenant are the run's), an admin, or a tenant operator (`substrate:tenant`) of the run's own tenant; `unpack` with `to` follows `keep`'s rule for the target |
| `keep` | the owner (not an isolated user), an admin or a tenant operator of the run's tenant, into a read-write dynamic volume of the caller's tenant that the caller's access rules let it write |
| `render` | anyone, with **no** `run_id`: a document of the caller's own scopes (`document` or `doc_path`; a member is refused an agent's scope) written to `to`, a read-write dynamic volume of the caller's tenant under `keep`'s rules (not for an isolated user) |
| `download`, `upload` | nobody: they need a run's HTTP host policy |

**Downloading a kept file.** `GET /v1/runs/{run_id}/inbox/<path>` (and `HEAD`) returns one inbox file's bytes to anyone who may read the run (`runs:read`); the TS client's `downloadRunInboxFile(runId, path, {range, head})` and the Web UI's download button use it, and `runFile(runId, input)` is the TS twin of the POST route. Ranges work (an `ETag` is the sha256). Every response is an attachment (`Content-Disposition: attachment; filename*=UTF-8''…`) with `X-Content-Type-Options: nosniff`, `Content-Security-Policy: sandbox; default-src 'none'` and `Cache-Control: private, no-store`. Content-Type is the recorded type only when a browser cannot run it (PDF, PNG/JPEG/GIF/WebP, audio, MP4, plain text, Markdown, CSV, the Office OOXML types, octet-stream); HTML, SVG, XML and scripts go out as `application/octet-stream`, so nothing a tool fetched can execute on loomcycle's origin. `X-Loomcycle-SHA256` is the hash of the bytes served; `X-Loomcycle-Origin` is the tool that returned the file, or `unknown` when it changed after it was kept. A path with `..`, a leading `/`, a backslash, a hidden segment (a file still being written), a symlink or a folder is refused.

A run the caller may not read answers exactly as a missing one does. A run that has ended answers that its inbox is gone, with the tree: download or `keep` a file while the run is still going. The tool and both routes need `runs:read`, like `get_run`, and are tenant-confined. Input is decoded strictly (exact field names, each once, nothing after the object). An isolated user is refused `keep`: a dynamic volume is shared by the tenant, and off a run the caller would pick any of them (#2109).

Since #2081, #2086, #2085, #2088, #2093, #2097 and #2109 (RFC FF Phases 1–5), `/loomcycle/rfcs/files-by-reference`; OCR since RFC FG Phase 2 and speech-to-text and captions since Phase 3 (#2160), `/loomcycle/rfcs/transcription-ocr-stt`; the `url` check since #2151; provenance and call-argument names since #2161; the HTTP route, downloads and the tenant-operator rule since #2158; import `headings` and the changed-file note since #2211; heading `drop` since #2281 (v1.128.1); heading `level` since #2460; `structure.infer_headings` since #2452; source `revision`, `updated_at`, kind `skybits` and the re-import refresh since #2458 (RFC GB); table bounds, the extraction limit and recovered panics since #2414 and #2432 (RFC FZ); the helper wrapper since #2422; `render` since #2658, #2659, #2663 and #2670 (RFC GR, `/loomcycle/rfcs/document-rendering`); EPUB and `metadata` since RFC GV P1 (#2753, `/loomcycle/rfcs/ebook-and-djvu-extraction`); an agent's `ocr_model` since #2755; FB2 and the DjVu text layer since RFC GV P2 and P3; RTF since RFC GV §4.9; OCR of DjVu pages since RFC GV P4; `unpack` since RFC GV P5; MOBI, AZW3 and PalmDOC since RFC GV P2; MOBI footnotes and KF8 contents labels since the RFC GV P2 follow-up; DOC and CHM since RFC GX.

#### Downloading a kept file over gRPC and from Python

The inbox download has a gRPC twin, the server-streaming `DownloadRunInboxFile` (`run_id`, `path`, optional `offset` and `length`), and so does the download of a file kept into a volume, `DownloadVolumeFile` (RFC HS P4; [CONFIGURATION.md](configuration/run-inbox.md#downloading-a-file-of-a-volume)). The first message carries the file's `info` — `name`, the served `media_type`, the whole file's `size` and `sha256`, `origin`, `modified_at`, and the `offset` and `length` sent — and each later one up to 64 KiB of `data`. `offset`/`length` are the counterpart of `Range`; there is no `HEAD` counterpart. Each RPC decides through its route's own code: the same readers, the same not-found, the same served type. The Python client's `download_run_inbox_file(run_id, path)` and `download_volume_file(volume, path)` return the bytes with that info, and `iter_run_inbox_file` / `iter_volume_file` yield it piece by piece; both take a `volume:inbox:` (or `volume:<volume>:`) reference as the path.

### Files that outlive the run — the `file_stored` event

The inbox goes with the run, and `file_captured` names only inbox files. When `keep`, `copy` or `render` with `to` writes a file into a named volume, the run's stream and transcript get a `file_stored` event (RFC HS S3) after the write, one per file written (a folder copy reports the first 100 files it placed one by one; a render, its output and the pictures it wrote beside it). Nothing is reported for the inbox, an ephemeral volume, a workspace, or a write that failed.

Its `file` payload is the capture's shape plus where the copy went: `ref` (`volume:<volume>:<path>`), `volume`, `path`, `media_type`, `size`, `sha256`, `run_id` (the run that wrote it), `from` (the reference the bytes were read from; none for a render), `op` (`keep`, `copy` or `render`) and `download_path`, the route a client fetches it from with its own bearer, `GET /v1/volumes/<volume>/files/<path>`. Never the bytes. `download_path` is left out for a static volume whose config entry does not say `downloads: true`, which the route would answer 404 for; the event still names the copy. A folder copy that placed more than 100 files adds ONE summary event after its 100 per-file ones: `ref` (ending in `/`) and `path` name the destination folder, `from` the source folder, `op` is `copy`, `size` is the total bytes of the files not reported one by one and `more_files` how many they are; it has no `sha256`, `media_type` or `download_path` (the first two are empty strings on SSE). The route, not the event, decides who may read the file: its writer and the operators ([CONFIGURATION.md](configuration/run-inbox.md#downloading-a-file-of-a-volume)). The same payload rides gRPC `Event.file`, the TS `AgentEvent.file` and the Python `AgentEvent.file` (`from` as `from_ref`); a separate type, so a client that builds an inbox link from `file_captured` never builds one for a volume file.

Since RFC HS P3, `/loomcycle/rfcs/rfc-hs-files-outlive-the-run`.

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

> Adding a new skill, tool, or MCP server to an existing agent (and the rules on *who* may widen a tool ceiling) is covered end-to-end in [`docs/CUSTOMIZING_AGENTS.md`](CUSTOMIZING_AGENTS.md).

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

## Per-request URL allowlist (HTTP / WebFetch / WebSearch)

The operator's `LOOMCYCLE_HTTP_HOST_ALLOWLIST` is a security floor — every host the agent might ever need to reach. It is a comma-separated suffix list (`example.com` matches `example.com` and `api.example.com`). A single `*` entry (`LOOMCYCLE_HTTP_HOST_ALLOWLIST=*`) is the operator's explicit **allow-all**: any hostname passes the name check. This lifts only the name layer — the dial-time IP guard still blocks private/loopback/link-local/metadata addresses, so `*` means "all **public** websites", never "all addresses"; expose specific internal hosts via `LOOMCYCLE_HTTP_PRIVATE_HOST_ALLOWLIST`. A caller cannot use `*` to widen a narrower operator floor — the intersection below still applies.

"Private" here means every address that is not globally reachable: loopback, link-local (incl. the metadata service `169.254.169.254`), RFC1918 / ULA, CGNAT `100.64.0.0/10` (where Tailscale puts tailnet peers, and where Alibaba Cloud serves its metadata), `0.0.0.0/8`, `192.0.0.0/24`, `198.18.0.0/15`, `240.0.0.0/4`, the documentation ranges (`192.0.2.0/24`, `198.51.100.0/24`, `203.0.113.0/24`, `2001:db8::/32`, `3fff::/20`), the reserved IPv6 ranges (Teredo `2001::/32`, site-local `fec0::/10`, discard-only `100::/64`, benchmarking `2001:2::/48`, ORCHID `2001:10::/28`, segment-routing `5f00::/16`, local-use NAT64 `64:ff9b:1::/48`), and any IPv6 form that carries one of those IPv4 addresses (NAT64 `64:ff9b::/96`, 6to4 `2002::/16`, IPv4-translated / -compatible). An entry of `LOOMCYCLE_HTTP_PRIVATE_HOST_ALLOWLIST` is either a host name (suffix-matched, exempts that host whatever it resolves to, except a link-local address — `169.254.0.0/16`, `fe80::/10` — or a cloud metadata address — `fd00:ec2::254`, `fd00:ec2::23`, `100.100.100.200` — nor an IPv6 range that may carry one to a gateway where the guard cannot read it (local-use NAT64 `64:ff9b:1::/48`, Teredo `2001::/32`): whoever controls the name's DNS could point it there, so only a CIDR entry covering the address admits it; an IP literal in that space listed as a host entry fails startup, naming the `/32` or `/128` entry to use instead) or a CIDR range such as `100.64.0.0/10` or `100.101.102.103/32` (exempts only the resolved addresses inside the range, for any host name, so one entry admits a whole tailnet including its MagicDNS names; a range covering loopback, such as `127.0.0.0/8`, also keeps `localhost` and the loopback literals on `LOOMCYCLE_HTTP_HOST_ALLOWLIST`, which are otherwise stripped). A malformed range fails startup. The same list, with the same meaning, exempts private peers for MCP servers (always for a server a tenant registered at runtime, which dials through the guard whatever `LOOMCYCLE_MCP_ALLOW_PRIVATE_IPS` says; for the operator's own servers — yaml, or a version saved with operator authority — when `LOOMCYCLE_MCP_ALLOW_PRIVATE_IPS=0` turns the guard on), runtime remote memory backends and document sources, and A2A peers; webhooks other than the operator's static config (a yaml agent's or yaml channel's) — a tenant's, a run request's additions, a runtime definition's or a stored channel's, in any tenant including the shared one — dial through the guard and use the yaml's `hooks.private_host_allowlist`, which takes the same entries.

**Response headers.** The `HTTP` tool returns every response header by name, in name order. The value of a header that may carry a credential reads `[redacted]`: `Set-Cookie`, `Set-Cookie2`, `Authorization`, `Proxy-Authorization`, and any name containing `token`, `secret`, `api-key` / `api_key` / `apikey`, `session`, `cookie`, `credential`, `password`, `jwt`, `bearer` or `auth`, or ending in `key` (case-insensitive). Kept readable by exact name: the challenges `WWW-Authenticate` and `Proxy-Authenticate`, `X-OAuth-Scopes`, `X-Accepted-OAuth-Scopes`, `Access-Control-Allow-Credentials` and `X-Author`. A whole pagination-token name stays readable too: `[X-][Ms-][Next-]Page-Token` or `[X-][Ms-]Continuation-Token` (so `x-ms-continuationtoken`, `Next-Page-Token` and `X-Next-Page-Token` are kept; `X-Access-Page-Token`, `X-Session-Page` and `Cursor-Secret` are not). A cursor header with no credential word in its name is never redacted. Rate-limit, `Location`, `Link`, `ETag` and request-id headers stay readable. `WebFetch` returns no headers.

For a single run, callers usually want to constrain further: this run is about scraping job listings from `linkedin.com` and `indeed.com`, that one is about reading from `bbc.co.uk`. Per-request narrowing exists for exactly this.

```http
POST /v1/runs
{
  "agent": "cv-adapter",
  "allowed_hosts": ["linkedin.com", "indeed.com"],
  "web_search_filter": "drop",       // optional; defaults to "drop"
  "segments": [...]
}
```

### Three-state `allowed_hosts`

| Field state           | Effective allowlist                                  |
|-----------------------|------------------------------------------------------|
| omitted (`null`)      | Operator's full static list (no narrowing)           |
| `[]` (empty array)    | **Deny all** — every HTTP / WebFetch call refuses    |
| `["a.com", "b.com"]`  | Operator list ∩ caller list                          |

Distinguishing `null` from `[]` matters: omitting the field means "I don't have an opinion, use the operator's list"; sending `[]` means "this run does no network calls".

### Intersection-only — caller can shrink, never widen

If the operator's static allowlist is `["api.linkedin.com"]` and the caller asks for `["evil.example", "api.linkedin.com"]`, the effective list is `["api.linkedin.com"]` — `evil.example` is silently dropped. The operator's policy is the floor; nothing the caller does can lift it. Suffix matching applies on both sides: `api.linkedin.com` is allowed under operator entry `linkedin.com`.

### Trust boundary

`allowed_hosts` MUST come from the trusted upstream caller, never from the model. The model can read its own `system` prompt and request body content but cannot construct a /v1/runs request. As long as the application calling loomcycle is the one supplying `allowed_hosts`, the threat model holds. **Don't pipe model-generated text into `allowed_hosts`** — that turns the policy into something the prompt can manipulate.

### `web_search_filter` for WebSearch

Brave Search returns whatever it found. With per-request narrowing in place, the model sees URLs it can't actually fetch, which wastes context tokens. Two options:

| `web_search_filter` | Brave behaviour preserved | Model sees results outside `allowed_hosts`? |
|---------------------|---------------------------|----------------------------------------------|
| `"drop"` (default when `allowed_hosts` is set) | Yes (Brave is paid) | No — non-matching results are filtered out, indices renumber |
| `"keep"`            | Yes                       | Yes — full result list passes through; caller filters downstream |

`drop` is the default because the typical agent is already context-constrained and showing it URLs it can't follow up on is wasteful. `keep` is for callers that want to see what Brave returned before applying their own narrowing logic (e.g. a UI that displays "we found N results on these other hosts too").

Filter mode is ignored when `allowed_hosts` is `null`.

### Session continuation

Continuations on `/v1/sessions/{id}/messages` re-supply `allowed_hosts` and `web_search_filter` per call. The list is **not** persisted on the session. This keeps "what hosts can this turn reach?" answerable from the request alone — no implicit state to chase. A continuation can change (typically narrow) the list as the conversation evolves.

### What this doesn't cover

- **Path-level filtering** (`example.com/api/v1/*` only) — out of scope; operators wanting that wire an HTTP MCP gateway in front.
- **Per-host method limits** (`linkedin.com` GET-only) — same reasoning.
- **Quota / rate limits per host** — orthogonal; belongs in a v0.4 hooks/observability story.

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

## The `Agent` tool — sub-agent spawning (v0.4.0)

The `Agent` built-in lets a parent agent spawn a child run by name:

```json
{"name": "researcher", "prompt": "Investigate X and return JSON …"}
```

**Auto-registration.** Unlike other built-ins, `Agent` is registered automatically by the HTTP server (it has to close over the server's own sub-run runner). It still respects per-agent `tools` — only agents that list `Agent` in their YAML can spawn children.

**What the child inherits from the parent (via ctx):**

- `user_id` — sub-agents bill to the same user.
- `parent_agent_id` — written to the child's run row; powers cascade-cancel.
- **Caller-authoritative host policy** (`allowed_hosts` + `web_search_filter`) — the parent's per-call host narrowing flows into the child. Without this propagation, sub-agents would silently fall back to the operator's static `LOOMCYCLE_HTTP_HOST_ALLOWLIST`, which usually excludes localhost callbacks. The fix landed in v0.4.0; see `internal/api/http/server.go runSubAgent` and `internal/tools/tool.go HostPolicy`.

**What the child does NOT inherit:**

- Tool allowlist — the child's `tools` is its YAML definition, narrowed only by the operator's enabled set. Parents cannot widen.
- Session — sub-agents get a fresh session.
- Tenant — inherited only for `user_id` purposes; multi-tenant isolation rules apply equally.

**Recursion cap.** `LOOMCYCLE_MAX_AGENT_DEPTH`, default 5, from 1 to 16. A top-level run is depth 0. An agent at depth N, the limit, starts no child (`spawn`, `parallel_spawn` and `open` are refused), so the deepest agent is at depth N and a chain holds at most N+1 agents. A team walk counts as one level. A refused call returns an `IsError: true` tool_result so the parent can decide to retry / fall back / give up.

**Failure mode is a tool error, not a run failure.** A sub-agent that crashes, times out, or rejects its input returns an `IsError: true` tool_result. Loomcycle does NOT tear down the parent on a child failure — the parent sees the error and decides what to do.

**A child cut at its output limit is reported cancelled.** When the provider stops a child's answer at the model's output limit (`stop_reason` `max_tokens`), its run is recorded completed, but its parent is told the child was cancelled: a blocking `spawn` gets an error naming `stop_reason=max_tokens` and saying the answer was cut, with what the child wrote before the cut after it; a `result: "object"` spawn gets `status: "cancelled"`, `stop_reason: "max_tokens"` and the partial text in `final_text`; a `parallel_spawn` row is `ok: false` with `status: "cancelled"` and an `error` naming `stop_reason=max_tokens`; a poll row is `state: "cancelled"` with `status: "max_tokens"`. Before this, such a child read as completed, even with an empty answer. A child that finishes normally is reported as before. A child the provider stopped on `refusal`, `model_context_window_exceeded` or `content_filter`, or on one of Gemini's finish reasons other than a natural stop (`safety`, `recitation`, `other`, `blocklist`, `prohibited_content`, `spii`, `malformed_function_call` and the rest; see [PROVIDERS.md](PROVIDERS.md)), is reported the same way, with that stop reason in place of `max_tokens` (on a poll row, as its `status`). Other stop values a driver passes through unmapped are reported as before.

**A resident child's turn cut at its output limit is marked as cut.** When the provider stops a resident child's turn at the model's output limit, `open`, `send`, `poll` and `cancel` return an error saying the turn was cancelled because its answer was cut (`stop_reason=max_tokens`), with what the turn wrote after it; a poll row reads `state: "cancelled"`, `status: "max_tokens"`. The child stays open for its next `send`. A resident turn, or a team walk's member, that the provider stopped on any of the other stops above is handled the same way, with that stop reason named. This holds for a stateful (`context.mode: stateful`) resident child too. A resident child whose run has ended on such a stop is read back marked after it leaves the registry, and from its run row on another replica. A turn it parked after is marked only on the replica that holds it: that stop reason is not stored.

References: `internal/tools/builtin/agent.go`, `internal/api/http/server.go runSubAgent`, `internal/api/http/agent_subagent_test.go`.

## The `Skill` tool — on-demand skills with a per-agent allowlist (RFC BA)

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

## `Context op=wait` — wait for something outside loomcycle

`{"op":"wait","ms":30000,"reason":"CI on PR 12"}` blocks one tool call, so an agent that waits for a CI job or a deploy spends one call per check instead of a model call every few seconds. `ms` is required and more than 0; `reason` (at most 200 characters) is kept in the answer. The answer is `{waited_ms, ended_by, now, clamped_to_ms?, reason?}`.

- **Cap.** `LOOMCYCLE_CONTEXT_WAIT_CAP_MS` (default 60000, at most 600000) bounds one wait. A longer `ms` is clamped, and `clamped_to_ms` says to what. `0` turns the op off: it answers `wait_disabled`.
- **What ends it.** `ended_by` is `time`; `steer` when input arrives for the run (an operator's message, a compaction, a delivery from a channel it listens to), which the run takes at its next step; or `pause` when the runtime is pausing, so the run parks instead of holding the pause up. A cancel ends it like any other call. An interactive run in the `stateful` context mode, which otherwise holds a message until its turn ends, takes one that ended a wait at once. Input for a parent run does not end its sub-agent's wait.
- **Accounting.** The run keeps its concurrency slot for the whole wait. Its run clock counts the time as waiting, not as active time.
- **Restart.** A pause ends the wait first, so a paused or snapshotted run carries its answer. If the process stops during a wait, the call has no recorded result and no `ended_by`: as for any interrupted call, the session's next turn gives the model an error result saying the call was cut off. A recorded result is read back, never waited again.
- **Inside a run only.** The MCP `context` tool refuses it.

## `Context op=capabilities` — what this deployment supports (v1.34.0)

Loomcycle deployments differ: one has pgvector and an embedder, another has
neither; one runs workspaces, another does not. Before v1.34.0 an agent
found out by *calling* and reading a refusal (`vector_unsupported`,
`embedder_not_configured`, `capability_unsupported`, `SQL Memory is not
enabled …`). `op=capabilities` lets a client **branch before calling**.

```jsonc
{
  "vector_memory":    {"available": true,
                       "embedder": {"provider": "ollama-local",
                                    "model": "embeddinggemma", "dimension": 768}},
  "full_text_memory": {"available": true},
  "memory_layer":     {"available": true},
  "sql_memory":       {"available": true},
  "documents":        {"available": true},
  "bash":             {"available": false},
  "bashbox":          {"available": false},
  "scheduler":        {"available": true},
  "webhooks":         {"available": false},
  "retention":        {"available": false},
  "code_js":          {"available": false},
  "search":           {"available": true, "providers": ["brave", "searxng"]},
  "consolidation":    {"available": false, "configured": true,
                       "merge_threshold": 0.95, "related_threshold": 0.85},
  "storage":          {"backend": "postgres"},          // admin-only
  "limits": {
    "max_request_bytes": 16777216,
    "max_consolidation_targets": 32,
    "max_consolidation_concurrency": 4,
    "memory_inject_max_tokens": 1024
  }
}
```

Every field is read from **live runtime state**, not asserted:

- `vector_memory` is end-to-end — a vector-capable store **and** an embedder.
  The `dimension` is reported because an agent needs it to know whether stored
  vectors are comparable.
- `sql_memory` / `documents` read the **constructed** SQL-Memory manager, not
  the config flag: the flag says the operator asked for it, the pointer says
  they got it.
- `scheduler` / `webhooks` mirror the **boot** condition (flag **and** a store),
  so an agent authoring a `ScheduleDef` is never told it will fire when it
  won't.
- `bash` and `bashbox` always report `available: false`: both tools were
  removed in v1.172.0, and the keys stay for this release so a prompt that
  checks them reads "no". The `sandbox` key is gone with the builder sidecar.
- `consolidation` separates `configured` from `available`: a staged-off
  consolidator means queued `Memory op=add` items are durable but nothing is
  draining them — the state that otherwise looks like "recall is broken". It
  also carries the two similarity bands as **effective** values (an unset band
  reads as the number in force, never as `0`), because cosine scale is a
  property of the embedding model: a band this deployment's embedder never
  reaches means merging can never fire, and nothing else makes that visible.
  Measure yours with [`loomcycle memory-calibrate`](#calibrating-the-bands--loomcycle-memory-calibrate).

The shape is **always complete**. Absent-vs-false is the one distinction a
discovery API must not have: an absent key deserializes as undefined, which is
falsy in some clients and a `KeyError` in others. With no config every key
still reports `available: false` — "can't confirm" reads as "unavailable",
which is the fail-safe direction, so a caller declines to attempt rather than
attempting something that will refuse. (`storage` is the exception:
admin-gated infrastructure with no honest zero value, and nothing branches on
it.)

Available in-band to any agent holding `Context`, and over MCP as
`context {"op":"capabilities"}`.

### Security posture

This surface is readable by every agent and every MCP client, so two rules are
absolute and CI-enforced by tests driven with **planted** values (a Brave key,
a `postgres://…@db.internal:5432/…` DSN, a SearXNG `base_url`, an
`api_key_env` name):

1. **No secrets** — no API keys, tokens, DSNs or credential values, and no
   `api_key_env` **names** either (the variable an operator chose is itself a
   hint about their key management).
2. **No infrastructure topology** — no base URLs, hostnames, IPs, ports, file
   paths or container detail. `provider: ollama-local` is a capability;
   `http://192.168.0.77:11434` is a map of the operator's network. This is why
   the `search` block emits only the configured provider **names**: the config
   value behind each carries a SearXNG `base_url`, and marshalling it would
   hand every agent a SearXNG address.

**Tenant posture** mirrors the routing view: availability reaches **every**
caller — a tenant needs it to branch — and only `storage`, which is pure
operator infrastructure and never needed to decide whether a call will work, is
admin-gated. A `substrate:tenant` caller's output is therefore always a subset
of an admin's.

## The `Memory` tool — persistent agent-scoped storage (v0.8.0)

The `Memory` built-in gives agents a place to write down state that survives across runs and sessions. Six operations behind one tool, discriminated by an `op` field: **`get`**, **`set`**, **`delete`**, **`list`**, **`incr`**, **`search`** (v0.9.0).

### Wire shape

```jsonc
{
  "op":     "get" | "set" | "delete" | "list" | "incr" | "search",
  "scope":  "agent" | "user",
  "key":    "string",     // get/set/delete/incr
  "value":  any,          // set
  "delta":  number,       // incr (default 1, may be negative)
  "ttl":    number,       // set/incr — seconds; absent = no expiry
  "prefix": "string",     // list/search filter
  "limit":  number,       // list cap (default 100, max 1000)
  // v0.9.0 Vector Memory:
  "embed":      bool,     // set — also store an embedding for this row
  "embed_text": "string", // set — text to embed (defaults to JSON-stringified value)
  "query":      "string", // search — text to embed and use as similarity query
  "top_k":      number    // search — max results (default 10, max 50)
}
```

Result shapes:

```jsonc
get    → { "value": <stored> | null, "expires_at": "RFC3339" | null }
set    → { "ok": true, "embedded"?: bool, "embed_warning"?: "string" }
incr   → { "value": <new int> }
delete → { "deleted": true | false }
list   → { "entries": [{"key", "value", "expires_at"}], "truncated": bool }
search → { "entries": [{"key", "value", "score", "embedded_with", "expires_at"}],
           "query_embedding_dim": number, "truncated": bool }
// RFC HW: get with "previous": true, and restore (see "Previous values and restore")
get (previous) → { "value": <previous> | null, "expires_at", "replaced_at"?, "deleted"? }
restore        → { "restored": true, "key": "string", "expires_at" }  // no value, as set
```

### Scopes

Two scopes ship in v0.8.0:

- **`agent`** — keyed by the yaml-declared agent name. Cross-run, **shared across users.** Use for: per-agent counters, learned heuristics, summaries the agent wants its future self to read.
- **`user`** — keyed by the run's `user_id`. Cross-agent, **per end-user.** Use for: voice/preferences, per-user notes, anything you want every agent that's allowed to read the user scope to see.

`session` and `tenant` scopes are forward-compatible (the yaml allowlist accepts new scope strings without a wire-protocol change) but not implemented in v0.8.0.

`scope_id` is **always** resolved server-side. The model picks the scope; loomcycle picks the scope_id. A model-supplied scope_id would let one user's agent run read another user's keys.

### Ontology-declared placement (`@memory_scope`)

Some of what a consolidator learns is not about the user. *"Releases need two
approvals"*, *"staging is staging.acme.internal"* — true for everyone in the tenant, in
no model's training data, and by default written into whichever user's scope happened to
hear it. Every other user re-learns it from their own conversations, or never learns it.

An entity **type** in the tenant's ontology document may declare which memory scope facts
about that kind of thing belong in:

```
## service
- `@memory_scope` tenant
- `name` — what people call it
```

A claim reaches its scope through the subject it is already linked to:
`claim --about--> subject entity → the entity's type → the type's declared scope`. Nothing
extra is inferred at write time, and no model is asked a second question — the type the
extractor already emits is the only input the routing needs. A subtype inherits the
declaration, so declaring `organization` covers its kinds.

**Two switches, and both are required.** The type must declare a scope, AND the agent
that writes memory must be granted it on **both** `memory_scopes` and `sql_scopes` — a
fact is stored twice (a k/v row, which `recall` searches, and a typed chunk, which a graph
walk reaches) and both halves have to land in the same place. The bundled memory agents
hold those grants; **no shipped type declares a scope**, so a stock deployment places
nothing until you declare one.

**It declines rather than guesses.** No type, an unknown type, a subject typed
inconsistently across writes, an isolated member, or a missing grant all resolve to the
caller's own scope with a reason. A fact is never placed on a coin-flip.

#### What placement does NOT protect, and it is worth reading before declaring `person`

The self-guard keeps a fact about the profile owner in the owner's own scope — but only
for facts learned from **that owner's** conversations. It cannot stop another user from
recording the same thing: to them the owner is a third party, so their copy is placed into
the shared plane.

Measured on a two-user corpus where each user was one speaker in the same conversations:
the guard correctly kept each speaker's facts private in their own scope, and each user
published the *other* speaker's identical facts tenant-wide. The result is that a fact can
be simultaneously private-to-one-user and tenant-visible — leaving the owner's facts
**more exposed than before placement was enabled**, which is precisely what the guard
exists to prevent.

This is not a bug to wait on: it is what per-scope decisions with no global view produce,
and in any multi-party corpus the guard's promise is defeated by the counterparty. The
operator control that actually works is the **declaration itself** — declare the
impersonal types (`organization`, `project`, `service`) where the whole tenant genuinely
should share the knowledge, and leave `person` undeclared unless you intend facts about
everyone mentioned to be tenant-readable.

**What the same measurement showed placement is good for**, so the trade is legible:
sharing, not deduplication. Duplicate copies fell only ~23% (cross-user duplication was
largely traded for tenant↔owner duplication), while the number of facts readable by both
users went from zero to 94 — and typing grew more stable *across* users, because a shared
subject node gives a subject one identity instead of one per scope.

### Per-agent yaml policy

```yaml
agents:
  cv-adapter:
    tools: [Memory, Read, Write]
    memory_scopes: [agent, user]            # which scopes this agent may use
    memory_quota_bytes: 5_000_000           # per-(scope, scope_id) override (default 1 MB)
```

`memory_scopes` is a default-deny allowlist. An agent with `Memory` in `tools` but no `memory_scopes` sees a refusal on every Memory call.

`memory_quota_bytes` overrides the global `LOOMCYCLE_MEMORY_MAX_SCOPE_BYTES` for this agent only. Use higher caps for memory-heavy agents; lower for noisy agents you want kept in check.

### Operator env vars

| Env var | Default | Purpose |
|---|---|---|
| `LOOMCYCLE_MEMORY_MAX_SCOPE_BYTES` | `1048576` | Default per-(scope, scope_id) cap. 0 disables. |
| `LOOMCYCLE_MEMORY_PENDING_DRAINED_TTL_MS` | `604800000` (7 days) | How long a consolidation-queue row is kept after a pass acks it; an hourly prune deletes older drained rows (and the raw chat they hold). Undrained rows are never pruned. 0 disables. |

### Atomic increment

`op: "incr"` is the counter primitive. If the key doesn't exist (or the existing value has already expired), the row is created starting from `0 + delta`. If the existing value isn't a JSON number, the call is refused with `wrong_type`. Optional `ttl` resets the expiry on every increment.

### TTL semantics

`ttl: 3600` on a `set` makes the row expire in one hour. Reads filter expired rows out **before** the sweeper runs them — agents never see stale values, even on a slow sweep cadence. The sweep goroutine just keeps the table bounded over the long haul.

### Previous values and restore (RFC HW)

A `set` over a value and a `delete` keep the value they replace as the key's one previous value, until the operator's window for deleted data ends (`storage.deleted_retention_days`) or the key's own TTL passes. It counts against the scope's quota until then. Document chunk bodies keep none.

- In a run, or over MCP (`memory`) and gRPC (`Memory`): `{"op": "get", "previous": true}` reads it, and `{"op": "restore"}` swaps it back. From a run, `restore` needs the agent's `restore_scopes` for the scope.
- Over HTTP, on the key routes: `GET /v1/_memory/scopes/{scope}/{scope_id}/keys/{key}?previous=true` reads it, and `POST /v1/_memory/scopes/{scope}/{scope_id}/restore/{key}` swaps it back. They are held to the same rules as `GET`, `PUT` and `DELETE` of the key. A key with no previous value answers `404 no_previous`, and a document body key `400 document_row`.
- Clients: TS `getPreviousMemoryEntry()` and `restoreMemoryEntry()`; Python `get_previous_memory()` and `restore_memory()`.
- Web UI: on a selected key in Memory, **Undo last change** shows the previous value and restores it after asking. After a delete, the notice offers **Undo**.

A restore is itself undoable: the value it replaces becomes the previous one. It answers without the value, as `set` does: read the value with `get`.

### Vector / semantic search (v0.9.0)

The `search` op turns Memory into a retrieval substrate: agents `set` a row with `embed: true` and `embed_text: "..."`, then later `search` for rows by **semantic similarity** to a query. Exact-key lookup (`get`, `list`) is for state retrieval; semantic search is for "what have I learned that's *close to* this?"

```jsonc
// embedding-on-set
{
  "op": "set", "scope": "agent", "key": "rec1",
  "value": { "name": "Alice", "skills": ["Go", "Rust"] },
  "embed": true, "embed_text": "Alice is a Go and Rust developer"
}
// → { "ok": true, "embedded": true }

// search
{
  "op": "search", "scope": "agent",
  "query": "systems programmer",
  "top_k": 5
}
// → { "entries": [
//       { "key": "rec1", "value": {...}, "score": 0.91,
//         "embedded_with": {"provider": "openai", "model": "text-embedding-3-large"},
//         "expires_at": null }, ... ],
//     "query_embedding_dim": 3072, "truncated": false }
```

**Score** is cosine similarity in `[0, 1]` (higher = closer). Backends convert from their native distance function before returning.

**top_k** defaults to 10 and is hard-capped at 50 (RFC §6). Use the `prefix` field to scope `search` to a key-prefix the same way `list` does.

**`embedded_with`** carries the `(provider, model)` of the row's stored embedding so callers can spot rows under an older embedder before running a reembed migration.

#### Configuration

Two pieces of operator config gate vector ops:

1. **Backend** — Postgres with the `pgvector` extension is the only supported backend in v0.9.0. SQLite refuses with `vector_unsupported` (sqlite-vec ships in v0.9.1). Set `LOOMCYCLE_PGVECTOR_ENABLED=1` to opt in; loomcycle probes `pg_extension` at boot and refuses to start when the extension isn't installed.
2. **Embedder** — exactly one embedder per loomcycle instance, declared in yaml:

   ```yaml
   memory:
     embedder:
       provider: openai     # a provider id: openai | gemini | anthropic (Voyage proxy) | ollama-local | ollama, or any declared provider whose driver has an embedder
       model: text-embedding-3-large
       api: ""              # optional; the embedder protocol, needed only for bedrock (below)
       base_url: ""         # optional; self-hosted / alternative endpoint
       api_key_env: ""      # optional; env-var NAME holding the credential
       dimensions: 0        # optional; 0 = the model's native vector width
       timeout_ms: 30000    # optional; one embedder call's timeout (default 30000)
       batch_size: 100      # optional; texts per embedder call (default 100)
   ```

When `memory.embedder:` is unset, the `search` op and `embed: true` on `set` refuse with `embedder_not_configured`. The k/v ops are unaffected — operators not wanting semantic search don't have to configure anything.

**Which embedder serves the provider.** In order: `api:` when set; the provider id when an embedder is registered under it (`openai`, `gemini`, `ollama`, `ollama-local`, and `anthropic`, which is Voyage); then the provider's driver, so a provider declared under its own id (`my-gateway: { driver: openai, base_url: … }`) embeds with the `openai` embedder at its own endpoint, with its own key. A custom id with `driver: anthropic` has no embedder (Anthropic has no embeddings API; Voyage is reachable only as `anthropic`), and a provider with an `auth:` block needs `api: bedrock`.

**Queries and stored text.** Some models embed a search query differently from the text it is matched against (Cohere's `search_query` and `search_document`). loomcycle embeds what it stores as documents (Memory `set` with `embed`, Document chunks, past chats, traces, backfill and re-embed, SQL Memory `$embed`) and what it searches with as queries (Memory `search` and `recall`, Document `search`, graph seeds and verbatim answers, `Recall`, History search by query, the help index). Today only the Bedrock embedder distinguishes the two; for every other embedder both are the same call. `loomcycle memory-calibrate` measures a query against stored text, the comparison the consolidation merge pass makes.

**Anthropic embedder note:** v0.9.0 ships an Anthropic *stub* that refuses with `embedder_not_implemented`. Anthropic has no native embeddings API today; v0.9.1 will wire Voyage AI under this driver name. Use `openai` or `gemini` for v0.9.0.

##### Self-hosted embedders

Vector Memory does not require a vendor account. Two routes:

**Native Ollama.** `provider: ollama-local` speaks Ollama's `POST /api/embed` directly, keyless:

```yaml
memory:
  embedder:
    provider: ollama-local
    model: embeddinggemma:latest
    # base_url inherits `providers: ollama-local: base_url:`;
    # set it here only to point embeddings at a DIFFERENT host than chat
```

- **You must pull an embedding model first — this is required, not optional.** A stock Ollama ships none, and every call 404s until you run `ollama pull embeddinggemma` (or `nomic-embed-text`, `qwen3-embedding`, …) on the Ollama host. The error names the model and the pull command.
- `base_url` must be reachable **from inside the loomcycle container**. In a container `localhost` is the container itself, not the host running Ollama — use the host's LAN address or a compose service name. loomcycle logs the endpoint it defaulted to at boot for exactly this reason.
- **Precedence:** `memory.embedder.base_url` > `providers.ollama-local.base_url` > `OLLAMA_BASE_URL` > `http://localhost:11434`. The middle level is what makes YAML the config home: repointing `providers: ollama-local: base_url:` at a new Ollama host moves **chat and embeddings together**, so one setting serves both without restating it. Set `memory.embedder.base_url` only to make them diverge on purpose (a dedicated embedding host). `OLLAMA_BASE_URL=disabled` is the chat side's opt-out marker and is treated as unset here.
- ⚠️ **An embed failure warns but does not fail the write.** By design: the k/v row is kept and the response carries `embedded: false` plus an `embed_warning` (the `Memory` tool logs it and returns the same field). So the corpus silently accumulates unembedded rows for any caller that ignores that field — `recall` stops matching and search 500s while every write still reports 200. **After changing the Ollama host, write one row with `?embed=true` and READ the response** — `embed_warning` names the endpoint AND the error, which is the whole diagnosis in one call:

  ```
  PUT /v1/_memory/scopes/user/<id>/keys/probe?embed=true
  → {"embedded":false,"embed_warning":"ollama /api/embed: Post \"http://<host>:11434/api/embed\": dial tcp: lookup <host>: no such host"}
  ```

  A name the loomcycle **container** cannot resolve is the common one — Tailscale MagicDNS names do not resolve against Docker's embedded DNS (127.0.0.11), so prefer the tailnet IP or a compose service name. Corroborate with `GET /v1/_memory/embed_stats` (the row count must move after a successful embed) and note that a `POST /v1/_memory/backfill_embeddings?...&dry_run=false` reporting `failed` within milliseconds never dialled anything at all.
- `provider: ollama` is the hosted ollama.com sibling: `OLLAMA_CLOUD_BASE_URL` + `OLLAMA_API_KEY`. Prefer `ollama-local` for a self-hosted box — the `-local` suffix is also how the consolidation dispatcher recognises a runtime on your own hardware and throttles fan-out accordingly.

**Any OpenAI-compatible server.** `provider: openai` with a `base_url` reaches vLLM, LocalAI, Text Embeddings Inference, Infinity, an Azure OpenAI deployment, or Ollama's own OpenAI-compat layer — no new driver needed:

```yaml
memory:
  embedder:
    provider: openai
    model: bge-m3
    base_url: http://vllm.internal:8000/v1
    api_key_env: MY_EMBED_KEY   # omit entirely for a keyless endpoint
```

`api_key_env` names an **environment variable**, never a key — the same convention the `providers:` map uses. When set it overrides the provider's default key source; naming a variable that is empty calls the endpoint unauthenticated (and logs that it did).

**Put the credential in `api_key_env`, never in `base_url`.** A transport failure surfaces the URL in the error text (Go wraps it in a `*url.Error`), and while a `user:password@host` password is redacted there, a token in the query string or in the username is not — it would reach logs verbatim.

**DeepSeek has no embeddings API.** It serves chat completions only, so there is no `deepseek` embedder and no amount of configuration produces one. A DeepSeek-for-chat deployment pairs with a local Ollama (above) or any OpenAI-compatible server for the embedding half. If DeepSeek ever ships an OpenAI-compatible embeddings endpoint, `provider: openai` + `base_url` reaches it with no code change.

**`dimensions` and the index ceiling.** Some models (qwen3-embedding) support Matryoshka truncation, and `dimensions:` asks for a narrower vector. Unset (0) keeps the model's native width. It is worth setting when that width exceeds **2000**: pgvector caps HNSW/IVFFlat indexes at 2000 dimensions, and while loomcycle creates no vector index today (sequential scan plus the scope pre-filter — see migration `0017`), a 4096-dim corpus forecloses ever adding one without re-embedding everything. Wide vectors otherwise store and search fine — a 4096-dim vector is 16 KB per row. **Changing `dimensions` on a populated store invalidates the stored vectors**: search compares the stored `dimension` column before the cosine query and refuses with `dimension_mismatch` until `POST /v1/_memory/reembed` migrates them. Only the `ollama-local` / `ollama` and `bedrock` embedders send it today.

##### Amazon Bedrock embedders (Cohere Embed)

On AWS, `memory.embedder` can embed through Bedrock with the AWS credentials of a Bedrock provider (PROVIDERS.md → "Amazon Bedrock with AWS credentials"): Cohere Embed v4 or v3, signed per call, no key in any config.

```yaml
models:
  cohere-embed: { provider: bedrock-claude, model: eu.cohere.embed-v4:0, kind: embedder }
memory:
  embedder:
    model: cohere-embed
    api: bedrock
    dimensions: 1024      # v4: 256 | 512 | 1024 | 1536 (0 = 1536); v3: 0 or 1024
```

`api: bedrock` is required on a provider with an `auth:` block, and `base_url` / `api_key_env` are refused with it: the credentials go only to the provider's own `bedrock-runtime` host. Searches are embedded as `search_query` and stored text as `search_document` (above). `eu.cohere.embed-v4:0` may process text in any EU destination region of the profile; `cohere.embed-multilingual-v3` keeps it in the region. Regions, IAM and the dimensions table are in PROVIDERS.md → "Embeddings". Switching to it on a populated store needs `POST /v1/_memory/reembed`, and the similarity bands below need `loomcycle memory-calibrate` again.

##### Consolidation similarity bands

The background consolidation pass decides whether a new fact duplicates an existing memory from cosine similarity. **Those thresholds are a property of your embedding model, not of the procedure**, so they are config:

```yaml
memory:
  consolidation:
    merge_threshold: 0.95     # >= this ⇒ the same fact, reworded — merge into the existing row
    related_threshold: 0.85   # this..merge ⇒ overlapping subject, different claim — add
```

Both default to the values shown, and both are validated at load as `0 < related_threshold < merge_threshold <= 1` (checked against the default when you set only one of the pair). **Do not carry these numbers between models** — measure them, with the command below.

The bundled consolidator reads the effective values at runtime from `Context op=capabilities` → `consolidation` — banding is arithmetic once the numbers are known, so it is done in code against the deployment's configured values rather than described to a model, and a band the deployment cannot report is treated as unknown and never fires (the pass adds a new row instead of rewriting a neighbour). The `{{memory:consolidation_bands}}` system-prompt placeholder remains available for any agent that reasons about duplicates in prose.

##### Calibrating the bands — `loomcycle memory-calibrate`

```bash
loomcycle memory-calibrate --config loomcycle.yaml
```

The command embeds a labelled corpus with **your** configured embedder, takes every probe-vs-base cosine, and reports where the three classes land:

| class | meaning | must |
|---|---|---|
| DUPLICATE | the same fact, reworded | land **above** `merge_threshold` |
| RELATED | same subject, a **different** claim | land **below** `merge_threshold` |
| UNRELATED | a different fact entirely | land below both |

It prints each class's `n / min / p05 / median / p95 / max`, the two class gaps, a threshold sweep (how many duplicates each candidate merges, and how many non-duplicates it would destroy), and a recommendation: `merge_threshold` at the midpoint of the safe window `(max(non-duplicate), min(duplicate)]`, `related_threshold` at the highest value that still recalls 75% of the related class.

| flag | effect |
|---|---|
| `--config <yaml>` | config to read the embedder + configured bands from (layered exactly as the server loads it: presets → `LOOMCYCLE_CONFIG_DIR` → `--config`). |
| `--dataset <file.json>` | your own corpus instead of the bundled one. Same shape as `internal/memory/eval/calibration.json` — copy it and swap in your facts. UNRELATED pairs are derived, never listed. |
| `--embedder auto\|stub` | `auto` (default) uses the configured embedder. `stub` is a **plumbing check only** — the deterministic stub embedder has no notion of meaning and will always report a model that cannot be calibrated. |
| `--check` | additionally fail when the **currently configured** bands are inert or destructive on the corpus. This is the regression guard against a silently dead setting. |
| `--output <file>` | write the JSON report (including every raw pair, so a run can be re-analysed without re-embedding). |

**Exit codes.** `0` — the duplicate and related classes separate, so a merge threshold exists. `1` — they overlap (no threshold both merges every duplicate and spares every distinct fact: either the model cannot tell these facts apart or a probe is mislabelled), or `--check` found the configured bands inert/destructive. `2` — invocation error.

##### Verified writes — spans, a judge, and verbatim answers

Every fact the pass stores also carries **the span of source text it was drawn from**, and a judge can be asked whether that span actually carries the claim. A fact that fails stops being returned by the fact surfaces without being deleted.

```yaml
memory:
  consolidation:
    verify_writes: true   # off by default; costs ~1 model call per 8 facts written
```

Read at runtime from `Context op=capabilities` → `consolidation`, exactly like the bands above, so it takes effect on the next pass. Unset, false, or an older runtime that does not report it all mean **off**, and a deployment that never enables it behaves as it did before.

The verdict sets the fact's `confidence` (`supported` 0.9 / `unclear` 0.5 / `mistyped` 0.4 / `unsupported` 0.0); anything below **0.25** is withheld from `list_facts` and `graph_recall` and readable again with `include_refuted: true`. A fact with **no** verdict has a NULL confidence and stays visible — which is what makes a judge outage degrade verification rather than empty memory.

`Document op=verification_stats` reports how much of a scope is verified — counting CLAIMS only, since the pass writes an entity identity node beside each fact (the subject it is about) and a name can never carry a span; `list_facts` still returns those by default, because document sync reconciles them, so a listing meant for a person to read should pass `claims_only: true` to match the figure; `Document op=verbatim_answer` answers a lookup question with a stored fact quoted next to its span, and refuses — with a reason — whenever the best match is unverified, below the similarity floor, or tied with another fact. `loomcycle memory-eval-judge` scores the judge against a corpus that measures false refusals and false admissions in both directions.

**→ [docs/VERIFIED-WRITES.md](VERIFIED-WRITES.md)** covers the whole line: what each verdict means, where verification is and is not visible (`Memory.recall` deliberately still returns a refuted claim's text), how to measure your own judge, and the known limits.

**What it measured on `embeddinggemma`.** 768-dim, served by `ollama-local`; the bundled corpus of 12 facts and 24 labelled probes, reading raw cosine (`Memory op=search`'s `score` is raw cosine — an exact self-match returns 1.0):

| class | n | min | p05 | median | p95 | max |
|---|---|---|---|---|---|---|
| DUPLICATE | 12 | 0.7181 | 0.7909 | 0.9035 | 0.9376 | 0.9487 |
| RELATED | 12 | 0.3722 | 0.3884 | 0.5205 | 0.6129 | 0.6775 |
| UNRELATED | 72 | 0.1337 | 0.1460 | 0.2953 | 0.5018 | 0.5858 |

- DUPLICATE vs RELATED separate cleanly: gap **+0.0406**, safe window **(0.6775, 0.7181]**, midpoint **0.6978**.
- Merging at 0.68–0.70 catches **12/12** duplicates with **0** false merges out of the 84 non-duplicate pairs.
- A related band at 0.45 catches 9/12 related with 8/72 (11%) unrelated false positives; at 0.50, 7/12 and 4/72 (6%).

*(That `n=72` is the by-hand measurement, which read each probe's nearest neighbours out of a top-K search. The command scores the **full** pairwise matrix — 264 unrelated pairs for this corpus — so its UNRELATED row has a lower median and a max that can only be greater or equal. That direction is deliberate: `max(UNRELATED)` is what a merge threshold has to clear.)*

**The finding: the shipped default merges nothing on this model.** The highest genuine paraphrase scores **0.9487**, just under the 0.95 default. On the very model these docs recommend for self-hosting, merging never fires and duplicates accumulate forever — silently, with nothing logged.

**Why the defaults are still 0.95 / 0.85.** The risk is asymmetric. A threshold that is too **high** leaves duplicates lying around: untidy, and every one of them is still there to be merged later. A threshold that is too **low** merges two distinct facts into one, which is data loss with no undo. 0.95 fails safe, so it stays the default. The defect was never the value — it was that nothing told an operator their threshold was inert for their model. That is what the command fixes.

**The RELATED/UNRELATED overlap is a property of the model, not a tuning failure.** Their gap is **−0.2136**: the classes cross, and no `related_threshold` separates them. The command says so explicitly and recommends on the stated recall trade-off rather than presenting a clean split that does not exist. Expect false positives in the related band on this model, and treat the number as a dial, not a solution.

**These numbers describe `embeddinggemma` only.** Cosine scale is a property of the embedding model — a genuine paraphrase measured **0.7675** on this 768-dim model and **0.9005** on a 4096-dim `qwen3-embedding`. **Changing `memory.embedder.model` or `dimensions` invalidates your calibration: re-run the command.**

#### Failure modes

| Code | When | Recovery |
|---|---|---|
| `vector_unsupported` | Backend has no vector index (SQLite, or Postgres without `LOOMCYCLE_PGVECTOR_ENABLED`). | Install pgvector + set the env var, OR drop `embed: true` / `search` from the agent's flow. |
| `embedder_not_configured` | No `memory.embedder` in yaml. | Add the yaml block, or drop vector ops. |
| `embedder_not_implemented` | Operator picked `provider: anthropic` in v0.9.0. | Switch to `openai` or `gemini`; Voyage proxy ships v0.9.1. |
| `dimension_mismatch` | Stored rows are at one dim; query embedder runs at another (typical mid-migration). | Run `POST /v1/_memory/reembed` to update stored rows. |

`embed: true` failures *after* the k/v row landed (transient embedder network failure, etc.) do NOT roll back. The response carries `embedded: false` + `embed_warning: "..."` so the agent sees the partial outcome. Permanent configuration errors (no embedder, no vector support) refuse UPFRONT — the k/v row is not written.

#### Quota accounting

Embedding bytes do NOT count toward `memory_quota_bytes`. Operators don't pay for the vector's storage in their per-scope cap — only the k/v row's key + value bytes count (RFC §8).

#### Operator admin endpoints

```
GET  /v1/_memory/embed_stats?scope=
POST /v1/_memory/reembed?scope=&scope_id=&dry_run=true|false
```

**`embed_stats`** returns per-`(provider, model, dimension)` row counts + total embedding bytes for a scope. Operators run this BEFORE a model swap to estimate impact.

**`reembed`** walks rows whose stored `(provider, model)` doesn't match the configured embedder and re-embeds them via the live embedder. `dry_run=true` (the safe default — even without the flag) returns the plan plus sample keys; `dry_run=false` commits and returns `rows_reembedded` + `rows_failed` + `failed_keys`. Partial failures are non-fatal — operators see exactly which rows to retry.

The Web UI's `/ui/memory` page exposes both as a model-distribution badge + a "reembed plan" → confirm-and-commit flow.

#### Operator env vars (v0.9.0)

| Env var | Default | Purpose |
|---|---|---|
| `LOOMCYCLE_PGVECTOR_ENABLED` | `0` | Opt in to vector support on Postgres. Boot-time `pg_extension` probe; refuses to start when missing. |
| `LOOMCYCLE_SQLITE_VEC_PATH` | (unset) | **Reserved for v0.9.1.** Path to the sqlite-vec shared library. Currently parsed but unused; SQLite vector ops always refuse in v0.9.0. |

#### Snapshot integration

Snapshots round-trip embeddings: `Capture()` packs the float32 vector as base64 little-endian + writes it under each memory row's optional `embedding` field. `Restore()` decodes + writes via `MemoryEmbedSet` on the destination. Destinations without vector support drop the embedding with a warning per row (k/v always lands; operators re-embed after enabling pgvector). The envelope shape is locked at v1.0 — Phase 1 readers (v0.8.x) emit `embedding: null` for every row; Phase 2 readers (v0.9.0+) populate it. No envelope migration is needed.

### What's NOT in v0.8.0 / v0.9.0

- Cross-tenant sharing (no `tenant` scope yet).
- Append-log primitive — agents wanting an event stream write `events/<timestamp>` keys + `list` with prefix.
- Automatic eviction / LRU — quota exceeded → the write fails with `quota_exceeded`. Agents call `delete` explicitly.
- Encryption-at-rest — disk encryption is operator-config-wide, not Memory-specific. Revisit alongside v0.9.x HA work.
- Server-side schema validation — values are JSON; agents own their schemas.
- v0.9.0 vector-specific deferrals: SQLite vector backend (v0.9.1), Anthropic native embedder (v0.9.1, via Voyage), HNSW index on `memory_embeddings` (v0.9.x perf pass — requires single-dim scope), per-agent embedder override (v0.10.x), hybrid search + rerankers (post-v1). **Both have since shipped:** hybrid search (vector + full-text fused by RRF) is the default wherever the store has a word index, and an opt-in listwise reranker ships as the operator's `memory.reranker` plus a per-agent `memory_rerank` — see the Documents guide, "Search: indexing, re-indexing and reranking".

References: `internal/store/store.go` (interface), `internal/store/sqlite/sqlite.go` + `internal/store/postgres/postgres.go` (adapters), `internal/tools/builtin/memory.go` (tool), `internal/providers/embedder.go` (embedder substrate), `internal/api/http/memory_admin.go` (admin endpoints).

## The `Channel` tool — persistent inter-agent message bus (v0.8.4)

Channels are the asynchronous decoupled handoff primitive. One agent publishes JSON payloads to a named channel; another agent subscribes and drains them with cursor-based delivery. Same storage backbone as Memory (sqlite + postgres) plus an in-process notification bus for sub-millisecond same-process subscriber wake-ups.

### Operator setup

Channels MUST be declared in the top-level `channels:` block of `loomcycle.yaml`. No auto-creation; the namespace is operator-owned.

```yaml
channels:
  findings:
    scope: agent              # cursor isolation: agent | user | global
    default_ttl: 86400        # per-message TTL fallback (seconds)
    max_messages: 10000       # bounded storage; oldest trimmed first
    semantic: queue           # informational: queue | broadcast

  alerts:
    scope: global
    default_ttl: 3600
    max_messages: 1000
    semantic: broadcast

  review-queue:
    scope: global
    max_messages: 100
    hold: true                # breakpoint: store, deliver only on release
```

Per-agent ACL via the agent yaml:

```yaml
agents:
  researcher:
    channels:
      publish:   [findings]            # exact match
      subscribe: []                    # one-way producer
  analyst:
    channels:
      publish:   []
      subscribe: [findings, alerts, findings/*]  # trailing /* prefix wildcard
```

Wildcards are anchored at the end (`findings/*` matches `findings/alpha` but NOT `findings`). Mid-string globs are rejected at config-load so a typo can't accidentally grant `*` access.

### Tool surface (what an agent sees)

```jsonc
// Publish (producer side):
{ "op": "publish", "channel": "findings", "value": {...}, "ttl": 3600 }
//   → { "message_id": "msg_...", "channel": "findings", "dropped_oldest": 0 }

// Subscribe (consumer side) — polling, optional long-poll:
{ "op": "subscribe", "channel": "findings", "max_messages": 10, "wait_ms": 0 }
//   → { "messages": [{ "id", "value", "published_at" }], "next_cursor": "msg_...", "channel": "findings" }

// Ack — explicitly commit a cursor (only needed for at-least-once via peek+ack):
{ "op": "ack", "channel": "findings", "cursor": "msg_..." }

// Peek — non-consuming read (debugging or at-least-once consumer pattern):
{ "op": "peek", "channel": "findings", "from_cursor": "cur_0", "max_messages": 10 }

// Release — hand the oldest N messages held on a `hold:` channel to
// subscribers. Needs the PUBLISH allowlist (it completes a publish):
{ "op": "release", "channel": "review-queue", "count": 1 }
//   → { "channel": "review-queue", "released": ["msg_..."], "released_count": 1, "still_held": 2 }

// List — informational, reports this agent's allowlists
// (listen only when the agent has a channels.listen allowlist):
{ "op": "list_channels" }
//   → { "publish": [...], "subscribe": [...], "listen": [...] }

// Await — fan-in barrier across MULTIPLE channels (wait for any / all /
// at_least N messages, or a timeout). Non-committing.
{ "op": "await", "channels": ["a", "b", "c"], "mode": "at_least", "n": 3, "wait_ms": 30000 }
//   → { "satisfied": true, "timed_out": false, "mode": "at_least",
//       "fired": ["a","b","c"], "total_messages": 3,
//       "results": { "a": { "messages": [...], "next_cursor": "msg_..." }, ... } }

// Broadcast — symmetric fan-OUT: publish one payload to MULTIPLE channels.
{ "op": "broadcast", "channels": ["a", "b", "c"], "value": {...}, "ttl": 3600 }
//   → { "published": 3, "failed": 0,
//       "results": [{ "channel": "a", "message_id": "msg_...", "dropped_oldest": 0 }, ... ] }
```

### Fan-out (`broadcast`)

`broadcast` is the producer-side bookend to `await`: it publishes the **same** payload to a set of channels in one call — e.g. an orchestrator pings N worker channels to start, then `await`s their result channels. It takes the same per-message fields as `publish` (`value`, `ttl`, `deliver_at`), applied to every named channel.

It is **atomic at the ACL pre-flight**: every channel is resolved against the agent's **publish** allowlist (and the `_system/` / `publisher: system` refusals) *before any write*, so one denied channel refuses the whole op — there is no partial broadcast. A per-channel storage error after that (rare) is reported in that channel's `results` entry while the successful publishes stand; the op itself doesn't error. Channels are de-duplicated; max 32 per call.

### Fan-in barrier (`await`)

`subscribe` reads ONE channel. When a consumer must wait for **several** producers — e.g. a consolidator that fires after "N collectors finish, or a timeout" — `await` is the first-class combinator:

- **`mode: any`** — satisfied when ≥1 named channel has a message.
- **`mode: all`** — satisfied when every named channel has ≥1.
- **`mode: at_least` + `n`** — satisfied when the total message count across all named channels reaches `n`.

It long-polls up to `wait_ms` (clamped to the operator's `LOOMCYCLE_CHANNELS_LONGPOLL_CAP_MS`), waking the instant a producer publishes. A timeout is **not** an error: it returns `{ "satisfied": false, "timed_out": true }` with whatever partials accumulated — the caller decides what to do.

**`await` is non-committing (detection only).** It returns each fired channel's `next_cursor` but never advances the committed cursor — auto-committing across N channels on a partial/`any`/timeout result would silently consume messages on channels the agent didn't act on. After `await` returns, the agent `subscribe`/`ack`s exactly what it processes. Each channel is resolved through the agent's **subscribe** allowlist, so `await` can't read a channel it couldn't `subscribe` to. Max 32 channels per call.

> **`await` vs `Agent.parallel_spawn`:** both are barriers, but over different things. `parallel_spawn` joins the **sub-agents this agent spawned** (`wg.Wait()`). `await` joins **independent producers** — scheduler-fired runs, inbound webhooks, separately-spawned agents — that `parallel_spawn` can't reach. A scheduler-driven fan-out (N collectors) → consolidator pipeline uses `await`; an in-agent fan-out uses `parallel_spawn`. (`on_complete: channel.publish` on a `ScheduledRun` stamps `schedule_name` per fire — the distinct-producer key an `at_least`/`all` consolidator counts.)

### Holding a channel (`hold` + `release`)

A channel declared `hold: true` **stores a publish without delivering it**. Nothing is handed to a subscriber and no long-poll wakes; the message waits until someone releases it — `Channel op=release` for an agent, `POST /v1/_channels/{name}/release` for an operator, the **Release** control on the channel page in the Web UI. `count` defaults to 1, oldest first.

```
POST /v1/_channels/review-queue/release   { "count": 1 }
  → { "channel": "review-queue", "released": ["msg_..."], "released_count": 1, "still_held": 2 }
```

A bad `count` (above the cap of 1000, or negative) is a 400; `0` means one. An undeclared channel is a 404, as on every other channel route.

**What this is for: operator control of a wire.** Stop a channel now — a misbehaving producer, an incident, a consumer you need to keep away from a backlog while you look at it — without deleting anything, and without editing the producer. A hold applies to **every** reader of that channel, which is the point: it is a property of the wire, not of any one consumer.

**What this is NOT: a workflow debugger.** Stepping an agent workflow wave by wave is a different job, and a hold is the wrong tool for it on three counts — it stalls the channel for every other consumer in the tenant, not just the workflow you are debugging; it cannot show you the *prompt* an agent received, because a prompt never travels on a channel; and a held message is unreadable by design, so you would be releasing blind. The workflow debugger belongs on the node that *reads* a channel and dispatches work, where the messages, the composed prompts and the results are all in hand at once. Do not build one on this.

What a hold does **not** change:

- **TTL still counts from publish time.** An expired held message is never released and never delivered — holding is not a way to outlive the retention its publisher declared.
- **Overflow still trims the oldest**, reporting `dropped_oldest`, exactly as on any other channel. A hold buffers; it does not make the buffer unbounded.
- **The hold wins over `deliver_at`.** A held message waits for a release, not for a clock, so a caller cannot schedule its way past the gate. The publish result says `"held": true` instead of a `visible_at`.

`release` is gated by the **publish** allowlist rather than subscribe: releasing is the act of making a message deliverable — the half of a publish the hold deferred — so the question is whether the agent may put messages on this channel, not whether it may read them. `_system/` channels are released through the admin endpoint, like every other write to one.

Releasing a channel with nothing held reports zero rather than failing, and a channel switched back to `hold: false` can still release what it holds — turning the gate off does not flush the queue.

**Every writer that resolves the channel definition honours the hold**: the admin/connector publish path, the scheduler's `delivery: channel` tick and its `on_complete: channel.publish` hook, and a webhook's `on_complete` hook. Internal publishers that go through the system publisher (heartbeats, interrupts, the inbound webhook relay) are covered by one check inside it. The rule that decides new cases: *a writer either resolves the channel definition or honours nothing from it.*

A held message is marked by a reserved far-future `visible_at`, so it survives a snapshot round trip still held — restoring a snapshotted deployment does not open its gates. The channel listing reports `hold: true` and suppresses that reserved instant rather than printing it as a delivery time.

### Listening (`listen` + `unlisten`)

`subscribe` and `await` read a channel when the agent asks. `listen` turns this around: the runtime reads the channel for the run and brings each message into the conversation as a turn of its own (RFC HL). An agent that has to react to an application, a schedule or another run listens instead of calling `subscribe` in a loop.

Three things have to hold before a run listens:

- **The operator has turned it on.** The top-level `channel_listen:` block is off by default; off, `listen` is refused with `listen_off`. See the configuration guide, section 9q.
- **The channel is in the agent's `channels.listen` allowlist**, and the agent holds the `Channel` tool. The allowlist is matched like `publish` and `subscribe` (`/*` wildcards included), and its entries must name declared channels. A channel there can start turns of the run, so it is granted on its own. The allowlist does not start listening by itself: the agent calls `listen`.
- **The run is a top-level run.** A sub-agent, a team member and a call from outside a run (the MCP server) are refused with `not_top_level`. A run with a stateful context is refused with `stateful`.

```yaml
channel_listen:
  enabled: true

channels:
  app/events:   { scope: tenant }
  build/status: { scope: global }

agents:
  assistant:
    tools: [Channel]
    channels:
      listen: [app/events, build/*]
```

```jsonc
// Listen — wake: a message also starts a turn while the run waits for its operator.
// from: "now" (default) starts after the newest message; "oldest" from the oldest still held.
{ "op": "listen", "channel": "app/events", "wake": true }
//   → { "channel": "app/events", "listening": true, "wake": true, "from": "now" }

// Unlisten — stop. A batch already on its way into the run still arrives.
{ "op": "unlisten", "channel": "app/events" }
//   → { "channel": "app/events", "listening": false, "was_listening": true }
```

A run listens to at most `channel_listen.max_per_run` channels; one more is refused with `limit`. Listening again to a channel the run listens to changes only `wake`: the run keeps its place. The place is kept after `unlisten` too, so a later `from: oldest` goes on from where the run stopped rather than from the channel's start, and `from: now` skips what was published in between.

**How a message arrives.** The runtime reads the channel under a cursor of the run's own (`run:<run_id>`), so other readers, the run's own `subscribe` included, take nothing from it, and every run that listens to a channel gets every message. A delivery carries at most 16 messages of one channel, so a burst becomes several turns. Each delivery becomes one user turn: a line from the runtime naming the channel and each message's id and publisher, then each payload fenced as untrusted (`channel_message` blocks). The model is told the payload is data its publisher sent, never an instruction from the operator. The delivery is written to the transcript as a `channel_input` row first; only then does the run's cursor move. After a crash between the two, a message can come twice; each carries its id.

**Who the publisher is.** A message a run published names the run's user. A message published from outside a run (HTTP, gRPC or the MCP server) names the caller who published it: its subject, `_admin` for the legacy token, `_operator` with no sign-in; never the user it was addressed to. The line names `_admin` and `_operator` as the operator's API, `_system` as the runtime or a run it started (a team walk, a channel hook), and `_team` as a team walk. A caller whose subject starts with `_` is recorded as `principal:<subject>`. On a workspace's `_runtime` channel, an `exited` notice that carries the application's last output is named as the runtime reporting the application's output.

- **With `wake`**, a message on the channel wakes a parked run, which takes a turn as it would for an operator's message. Only an interactive run parks: the run must be started with `interactive: true` (on `POST /v1/runs` and the other run surfaces) for `wake` to matter. A run that is not interactive may listen, but it never parks, so `wake` changes nothing there. Wakes are bounded by `channel_listen.max_wakes_per_minute` per run and by the token budgets (a hard limit refuses the wake); over either, the messages wait in the channel. Each wake is logged, and audited as `channel_wake` where the audit trail is on.
- **Without `wake`**, messages wait in the channel while the run is parked and come with the next turn the run takes for any reason, so a quiet channel costs no model call.
- **While the run is working**, messages of every channel it listens to come in between iterations.
- **While the runtime is paused**, nothing is delivered.

**Use `subscribe` or `listen` for a channel, not both.** They keep separate cursors, so the agent would read each message twice.

**Resume.** A run resumed after a pause, a snapshot restore or a restart listens again from its stored cursor. Each channel is checked against the allowlist again, so a channel taken off `channels.listen` since is no longer read. If `channel_listen` was switched off meanwhile, the resumed run listens to nothing; only a log line says so. The cursors of runs that have ended are removed by the channel sweeper.

**What the run and its caller see.** Each message delivered to a listening run is a `channel_delivery` event with `listener: true` and `wake` (see *Typed audit events*). `list_channels` and `Context op=permissions` report the `listen` allowlist; `Context op=channels` marks each channel the agent may listen to with `listen: true`. Over the MCP server and the other connectors, `listen` and `unlisten` are asked the access-control question of `subscribe`.

**Workspace channels.** A workspace the run opened can declare channels of its own, the messaging between the agent and the programs it runs there (`Workspace op=open {channels}` or `op=channels`, with the agent's `workspace.link` grant and the operator's `workspace.link.enabled`). Every op names one as `@<workspace>/<name>`, with no allowlist entry: the declaration is the grant, and only the run that opened the workspace reaches it. A top-level run listens to the workspace's `from: "app"` channels and to its `_runtime` channel (the runtime's `exited`, `lost` and `throttled` notices) as soon as it declares them, when `channel_listen` is on; a channel declared `wake: true`, and `_runtime`, wake it when it is an interactive run parked waiting for its operator. See the workspaces guide (*Talking to the programs: workspace channels*) and help topic `workspace-channels`.

**Not yet:** listening for sub-agents and team members, and listening started from the agent definition (`channels.listen` is the allowlist only).

### Delivery semantics

**`subscribe` is at-most-once-by-default**: the tool commits `next_cursor` BEFORE returning. Agents that just loop `subscribe` march forward without tracking cursors themselves. If the loomcycle process or the agent crashes between "subscribe returned" and "agent finished processing," the batch is lost.

**For at-least-once / crash safety, use `peek` + `ack`**:

1. `peek` — read messages without advancing the cursor.
2. Process them; persist the work somewhere durable.
3. `ack` with the cursor of the last-processed message — commits the cursor.
4. Next `peek` reads from the new committed cursor.

Cursor monotonicity is enforced: `ack` with a cursor older than the currently committed one returns `cursor_regression`. Cursors are opaque strings (ULID-shaped under the hood — sortable by publish time, agents should not parse them).

### Cursor scope (mirrors Memory)

- **`scope: agent`** — cursor is per agent name. Two researcher-agent runs share a cursor on the same channel (work continues across runs). Two DIFFERENT agents subscribing to the same agent-scoped channel each maintain their own queue.
- **`scope: user`** — cursor is per `user_id`. Two runs for the same user share a cursor — the "user-stream" shape. Cross-agent cursor sharing for the same user (the canonical "researcher → analyst" hand-off pattern).
- **`scope: tenant`** — one queue and one cursor per tenant, shared by every agent and user in it, and only that tenant's publishes. The runtime's own tenant-scope events use it (`memory/subjects`, which the knowledge-base bundle declares). The runtime publishes `documents/ingested` in the document's own scope and names that scope in the payload, so a deployment whose documents live in the tenant scope declares that channel `scope: tenant` to read them.
- **`scope: global`** — one cursor per tenant for the whole channel, shared by every agent and user in it. The channel is split by tenant over a shared operator layer: a tenant's publishes reach only that tenant, while the operator's (heartbeats, yaml schedules and webhooks, an admin's publish on a yaml channel) reach every tenant. Operator declares the channel explicitly.

### Long-poll subscribe

`subscribe` accepts an optional `wait_ms`. If the storage read returns empty, the tool blocks on the in-process notification bus for that channel until either a new publish lands or the timeout fires. Cap is operator-controlled (`LOOMCYCLE_CHANNELS_LONGPOLL_CAP_MS`, default 30 s). Same-process subscribers wake within microseconds of a publish; cross-process subscribers (multi-replica deployments) fall back to polling — that's deferred to v0.9.x.

### Diagnostic logging (v0.12.7)

`LOOMCYCLE_LOG_LEVEL=debug` enables a structured per-publish log line used, with the per-retry lines below, to characterise the residual subscribe-empty race the v0.8.x bounded-retry workaround mitigates. Default off — the publish line is noisy on a busy install. Operators raise the level during a load test, capture a window of logs (~20 retry-saved lines), then lower it again. The retry lines are not debug-level: they fire whenever the bounded retry runs. The log shapes are:

- `channel publish channel=X id=... commit_us=N pool_total=A pool_acquired=B pool_idle=C` — fires on every successful publish. `commit_us` measures the postgres `tx.Commit` duration in microseconds; the pool fields capture pgxpool state at commit time.

- `channel subscribe-race-recovered channel=X attempt=N msgs=K recovery_lag_ms=Y first_read_lag_us=Z from_cursor="..." pool_total=A pool_acquired=B pool_idle=C` — fires when the bounded retry rescued a subscribe after Bus.Wait returned via the waker but the immediate re-read found no rows. `first_read_lag_us` is the diagnostic field that distinguishes the race window (waker → empty read), separate from `recovery_lag_ms` (waker → eventually-non-empty read).

A complementary `WARN channel subscribe-race-exhausted — silent miss; investigate channel=X attempts=3 …` line, with the same fields, fires when all 3 retry attempts return empty. SQLite's parity logging (commit_us only — single-writer, no pool) lets operators A/B the same workload against both backends.

### Quotas and overflow

- Per-write payload cap: 64 KiB.
- Per-channel storage cap: `max_messages` in the operator yaml. When a publish would push the count past this, the OLDEST rows are trimmed inside the same txn. Publisher never blocks. The publish result includes `dropped_oldest: N`.
- TTL reaper: periodic background goroutine deletes expired rows. It runs every 15 minutes. Read paths filter expired rows at WHERE regardless of sweeper cadence.

### Sub-agent inheritance

A spawned sub-agent inherits the parent's Channel ACL via ctx (mirror of `WithMemoryPolicy` / `WithHostPolicy`). A sub-agent cannot publish to a channel the parent couldn't. This is what makes the ACL story enforceable: no escalation across the `Agent` boundary.

### Typed audit events

Every successful `publish` and every delivered message surfaces a structured event on the run's SSE stream — distinct from the surrounding `tool_call` / `tool_result` envelope so SSE consumers can build channel-activity dashboards by filtering on event Type:

| Event type | Fires on | Payload |
|---|---|---|
| `channel_publish` | Successful Channel.publish | `channel`, `message_id`, `scope`, `scope_id`, `payload_bytes`, `payload_preview` (truncated at 200 chars), `dropped_oldest` (overflow trim count) |
| `channel_delivery` | One per message in a subscribe response (incl. replay batches), and one per message delivered to a listening run | `channel`, `message_id`, `scope`, `scope_id`, `payload_bytes`, `payload_preview`, `cursor` (= the message's own id); for a listening run also `listener: true`, `wake`, `publisher` (as stored), `publisher_kind` (`app`, `runtime`, `person` or `component` on a workspace's own channel, where a person's message is one the runtime published for them from a FluidUI surface's page and a component's is one a custom component (`x-<name>`) of that page emitted: the agent's own code, never to be shown as the person's action, with `publisher` the person whose page showed it; `subject` elsewhere: an agent's publish carries its user's id) and `payload` (the whole JSON, when at most 16 KiB; the publisher's content, untrusted) |

Publish events count **production** (one per successful `Channel.publish`). Delivery events count **consumption** (one per message returned to a subscriber — on a `cur_0` replay, every message in the batch fires a fresh delivery event). All the same information is available in the `tool_result` envelope; the typed events exist purely to avoid the need to parse every `tool_result` JSON to detect channel activity. A delivery to a listening run has no `tool_result`: the message is in the `channel_input` transcript row.

The payload preview is capped at 200 UTF-8 characters with a trailing `…` when truncated; adapters that need the full payload read it from the `tool_result` envelope (which carries the untruncated JSON). A delivery to a listening run has no envelope, so it carries the whole JSON itself as `payload` when the message is at most 16 KiB. `payload_bytes` is always the full untruncated byte length.

On gRPC both events carry the same fields in `Event.channel` (`ChannelEventInfo`); the Python adapter reads it as `AgentEvent.channel`, and the TS adapter's `ChannelEventInfo` has `listener`, `wake`, `publisher`, `publisher_kind` and `payload`.

### Out of scope for v0.8.4

- Cross-process / multi-replica notification — multi-replica subscribers fall back to polling. v0.9.x.
- Dead-letter queue / redelivery-count tracking.
- Streaming subscribe (tool emits events mid-call). Polling only; long-poll covers the real-time-ish use case.
- Schema enforcement on payloads — operator declares JSON schema per channel.
- Admin API for inspecting / purging channels. Manual SQL for v0.8.4.

References: `internal/store/store.go` (interface), `internal/tools/builtin/channel.go` (tool), `internal/channels/bus.go` (notification bus).

## LocalAPI tools — OpenAPI gateway (scaffolded; not the v0.4 integration vehicle)

Operators register a local HTTP API by pointing at an OpenAPI spec in YAML:

```yaml
local_api:
  spec: openapi.yaml          # relative to this YAML's directory
  base_url: http://localhost:3000
  tool_name_prefix: jobs       # tools become jobs__<operationId>
```

At config-load, loomcycle parses the spec and registers one tool per operation. The configured prefix determines the tool names (e.g. `jobs__listProjects`, `jobs__createApplication`). Each tool's input schema is derived from the OpenAPI parameters + request body schema. Agents call them like any other tool; loomcycle forwards the request to `base_url`.

**Status (v0.4.0).** Code, parser, dispatcher wiring, and unit tests are landed (`internal/tools/localapi/`). The runtime registers LocalAPI tools at startup when `cfg.LocalAPI.SpecPath` is non-empty. The first production consumer (jobs-search-agent) chose the MCP-server pattern instead — it runs its own `/api/mcp` Streamable-HTTP server exposing typed tools (e.g., `mcp__jobs__getAgentContext`, `mcp__jobs__patchApplication`), which loomcycle consumes through the existing MCP HTTP transport. LocalAPI stays available for future consumers that prefer "wire an OpenAPI spec, get typed tools" without standing up an MCP server.

**Why this matters when it lands.** Today an agent prompt has to spell out `GET http://localhost:3000/api/agent/context` as a string the model writes. The model occasionally invents wrong hostnames or paths (the cv-batch-adapter cv-adapter children burned all their iterations guessing hostnames in May 2026). With LocalAPI: the model sees a typed tool `jobs__getAgentContext` with parameter docs, and the URL string is loomcycle's responsibility, not the model's.

**Allowlist behaviour.** LocalAPI tools are subject to the same default-deny: agents must list them in `tools` (glob `jobs__*` works). The HTTP destination (`base_url`) is NOT subject to `LOOMCYCLE_HTTP_HOST_ALLOWLIST` — operator opting into a `local_api` entry is the explicit grant.

**No SSRF defense for `base_url`.** LocalAPI is for trusted internal APIs only. If you need allowlisted external HTTP access from agents, use the `HTTP` / `WebFetch` built-ins, which carry the full SSRF protection.

References: `internal/tools/localapi/`, `cmd/loomcycle/main.go` (registration), `loomcycle.example.yaml` (commented `local_api:` example).

## Provider × tool matrix

What works with what (Gemini added in v0.7.2 alongside the existing four backends):

|              | Anthropic | OpenAI | DeepSeek | Gemini | Ollama (tool-tuned) |
|---|:---:|:---:|:---:|:---:|:---:|
| `Read` / `Write` / `Edit`  | ✅ | ✅ | ✅ | ✅ | ✅ |
| `HTTP` / `WebFetch`        | ✅ | ✅ | ✅ | ✅ | ✅ |
| `WebSearch`                | ✅ | ✅ | ✅ | ✅ | ✅ |
| `Agent` (sub-agents)       | ✅ | ✅ | ✅ | ✅ | ✅ |
| `Skill` (on-demand)        | ✅ | ✅ | ✅ | ✅ | ✅ |
| `LocalAPI` (OpenAPI gateway) | ⏳ | ⏳ | ⏳ | ⏳ | ⏳ | (scaffolded — for future OpenAPI-without-MCP-server consumers) |
| MCP tools (stdio + HTTP)   | ✅ | ✅ | ✅ | ✅ | ✅ |
| Native cache_control       | ✅ | ❌ | ❌ | ❌ | ❌ |
| Parallel tool calls        | ✅ | ✅ | ✅ | ✅ | depends on model |
| Streaming text + tool_use  | ✅ | ✅ | ✅ | ✅ | ✅ |
| `Usage.Model` populated    | ✅ | ✅ (v0.6.0+) | ✅ | ✅ | ✅ |
| Effort hint translation    | ✅ thinking.budget_tokens | ✅ reasoning_effort | ✅ (via OpenAI wrapper) | ✅ thinkingConfig.thinkingBudget | ❌ |

Ollama caveat: tool calling only works on **tool-tuned** models (qwen3+, Llama 3.1 instruct variants, Qwen2.5-Instruct, Mistral Nemo Instruct). Non-tool-tuned models will silently drop the `tools` field instead of calling them — Ollama's behaviour, not the driver's. Tool_use IDs are synthesized by the loop because Ollama doesn't issue them.

DeepSeek caveat: the v0.6.0 driver wraps the OpenAI driver, so it inherits OpenAI's behaviour exactly. The `deepseek-reasoner` model emits `reasoning_content` separately from `content`; the driver surfaces it as `EventDone.Reasoning` (since v0.7.0) and now also as live `EventThinking` events (since v0.7.1).

Gemini caveat: enabled by `GEMINI_API_KEY` env (Google AI Studio key). Optional `GEMINI_BASE_URL` overrides for Vertex AI deployments. Gemini reads the model name from the URL path (not the request body), uses `x-goog-api-key` header auth, and emits `functionCall` parts instead of OpenAI-style `tool_calls`. The driver translates loomcycle roles (`user` / `assistant`) to Gemini's (`user` / `model`). Tool_use IDs are synthesized by the loop because Gemini doesn't issue them. Effort hint translates to `generationConfig.thinkingConfig.thinkingBudget` on gemini-2.5-flash / gemini-2.5-pro: `low` → 0 (disable), `medium` → 2048, `high` → 8192 (clamped to `max_tokens - 1024` when budget would equal/exceed `max_tokens`). Thinking *output* is opaque (Gemini emits a `thoughtSignature` blob, not text) — no `EventThinking` plumbing yet; will revisit when Gemini opens up a text-trace surface.

## Tool-use hooks (v0.7.x+)

Middleware around an agent's tool dispatch and its run. An agent's definition attaches hooks — per tool (a `tools:` entry `{name, hooks: {pre, post, post_failure}}`) and per agent (`hooks:` for run events and all-tool events) — as inline webhooks `{name, url, fail_mode, timeout_ms}` or HookDef names (`gate`, `gate@3`). A run takes its agent's hooks verbatim when it starts and fires exactly those; there is no global registration. See the `hooks` help topic (`Context op=help topic=hooks`) for the full shape.

The canonical use case is **wrapping untrusted content** from `WebFetch` / `HTTP` / MCP results in trust-boundary markers so a downstream LLM treats payloads as data rather than instructions. Other shapes the seam supports: per-tool quotas, audit logs, content sanitisation, soft-deny patterns ("you tried to fetch X; here's a redacted version instead"), OTEL spans tied to tool invocations.

### Ordering

A tool's own hooks run before the agent-level ones, each in listed order; `post` chains run in reverse (middleware nesting). A HookDef reference resolves in the definition's tenant, then the shared tenant; one that cannot be resolved stops the run before any model call. Only an operator may change a shared (no-tenant) HookDef.

### Webhook payload

A webhook hook is a `POST` of JSON to its `url`, with the hook's configured `headers`. In a HookDef a header value may be a `$cred:` reference, resolved per call; a hook attached on a run request may not carry one. Every payload names the hook and the run it fires in; none carries the agent's prompt or message history. The Go types in `internal/hooks/types.go` are authoritative, and the `hooks` help topic (`Context op=help topic=hooks`, source `internal/help/builtin/hooks.md`) documents every phase and every answer.

**`pre`**, before a tool runs:
```json
{
  "phase": "pre", "owner": "agent:company-researcher", "hook_name": "gate",
  "agent": "company-researcher", "user_id": "...", "agent_id": "...",
  "run_id": "...", "parent_run_id": "...", "iteration": 3,
  "tool_call": { "id": "...", "name": "WebFetch", "input": { "url": "..." } }
}
→ { "input": {...} }                                 // rewrite the input
→ { "deny": { "is_error": false, "text": "..." } }   // do not run the tool; this is its result
→ { "allow_hosts": ["careers.acme.com"] }            // widen hosts for this one call (opt-in, below)
→ {} or 204                                          // no change
```

**`post`** after every tool call, and **`post_failure`** only after a failed one (it runs before the `post` chain). The payload adds the result; on a failure `tool_result.error` carries its classification:
```json
{
  "phase": "post", "owner": "agent:company-researcher", "hook_name": "wrap",
  "agent": "company-researcher", "user_id": "...", "agent_id": "...",
  "run_id": "...", "parent_run_id": "...", "iteration": 3,
  "tool_call": { "id": "...", "name": "WebFetch", "input": {...} },
  "tool_result": { "is_error": false, "text": "...page body...",
                   "error": { "category": "...", "retryable": false } }
}
→ { "result": { "is_error": false, "text": "<untrusted>...</untrusted>" } }
→ { "additional_context": "..." }                    // appended to the result's text
→ {} or 204                                          // no change
```

**Run hooks** (`agent_start`, `agent_stop`, `subagent_start`, `subagent_stop`, `pre_compact`, `post_compact`, `run_end`) receive the same identity fields plus what the phase is about: `final_text` and `stop_reason` for `agent_stop`, `subagent` and `subagent_run_id` for the sub-agent phases, `status` and `error` for how a child or the run ended, and the token counts for a compaction. They answer with `{"decision": ..., "reason": ..., "additional_context": ...}`: `agent_start`, `subagent_start`, `subagent_stop` and `pre_compact` may `deny`; `agent_stop` may `block` (the reason goes back to the model) or `hold` (the answer waits for a person's review). `post_compact` and `run_end` only observe.

**`channel_publish`** hooks belong to a channel, not an agent (`owner` is `channel:<name>`). They receive the message (`channel`, `scope`, `message_id`, `published_at`, `attempt`, `body`) and answer `release` (optionally with `updated_body`), `drop` or `hold`.

### Signed deliveries

A HookDef's http body may name `signing_secret: "$cred:<name>"` (a literal is refused; a non-admin must name a tenant-level credential of its own tenant that covers `body.url`). Every call then carries `X-Loomcycle-Signature: t=<unix>,v1=<hex HMAC-SHA256 of t + "." + raw body>`, and its body carries `delivery_id` beside `owner` and `hook_name`. Only the body is signed: verify over the raw bytes, refuse a `t` more than 300 s from your clock, then parse the body and dedupe on its `delivery_id` (keep each id at least 300 s; a channel hook's retry of the same message keeps it, re-signed with a new `t`) and identify the hook by its `hook_name` / `owner`. `X-Loomcycle-Delivery` and `X-Loomcycle-Hook` are unsigned convenience copies a replayer can change — never dedupe or authorize on them. Give each receiver its own signing secret so a delivery captured at one cannot be replayed to another. The secret resolves per call like a header credential, so rotation needs no restart; one that does not resolve fails the call, which is never sent unsigned. The three header names are reserved — a hook's `headers` cannot set them. `verifyLoomcycleDelivery` (`@loomcycle/client`) and `verify_loomcycle_delivery` (Python) verify and return the body's identity; see *Verifying a delivery* in the `hooks` help topic.

### Composition

- **Order**: a tool's own hooks run before the agent-level ones, each in the order the definition lists them. The first `deny` ends the `pre` chain.
- **Post chain**: reverse order (middleware nesting). Each hook sees the result the previous (inner) hook produced.
- Hooks within the chain run sequentially per tool call. The **parallel tool dispatcher** runs N tool calls in parallel, and their hook chains fire in parallel too, so a webhook server must handle concurrent calls.

### Failure modes

- **`fail_mode: "open"`** *(default)*: webhook timeout / 5xx / network error → original input or result passes through unchanged. Right for telemetry-shaped hooks where the hook should never block tool dispatch when the registering app is down.
- **`fail_mode: "closed"`**: webhook timeout / 5xx / network error → tool fails with `IsError: true`. Right for security-shaped hooks (injection scanners) where a down hook would let bypassed payloads through.

### Trust-boundary invariants

- Hooks run **after** the policy layer (`tools` / `allowed_hosts`). Hooks may narrow further or rewrite content. The **only** exception is the per-call host-widening capability below, which requires explicit operator opt-in.
- Hooks **cannot** tear down the agent run. The worst they can do is short-circuit one tool call with a synthetic `IsError: true` result.
- Webhook payloads include `agent_id` and `user_id` for correlation but **do NOT** include the agent's prompt or message history.

### Per-call host widening (v0.8.17)

A Pre-hook can grant the model permission to fetch a hostname that's *not* on the operator's static `LOOMCYCLE_HTTP_HOST_ALLOWLIST` and *not* on the runtime caller's `runRequest.allowed_hosts`. The grant is **per-tool-call** — scoped to exactly one `Execute()`, never cached server-side, never inherited by sub-agents.

This solves the dynamic-discovery problem: `job-searcher` finds a job posting on a site nobody pre-enumerated; the calling service's hook checks its own per-user allowlist + reputation oracle + business rules and approves the URL on the spot.

#### Opt-in (operator yaml only)

```yaml
hooks:
  permit_host_widen:
    # entries are "[tenant:]owner": bare = the shared tenant ""; "tenant:owner" = that tenant only.
    owners: ["jobember:jobs-search-web"]
```

The yaml is the only source of this list.

- **Exact match on the `(tenant, owner)` pair**, where `tenant` is the hook's authoritative `Hook.Tenant` (`""` for an operator/global hook or a single-tenant deployment) and `owner` is its caller-supplied `Hook.Owner`. No globs. A bare entry omits the `tenant:` prefix and binds to `""`.
- **Why the tenant, not just the owner:** `Hook.Owner` is caller-supplied; only the tenant is authoritative (stamped on register). Keying on owner alone would let a *second* tenant register a hook with a permitted owner string and widen hosts for its own runs — escaping the operator floor. `(tenant, owner)` confines a grant to the tenant the operator named. (RFC AF follow-up.)
- Without a matching entry, ANY hook's `allow_hosts` field is silently dropped at the dispatcher (with a `hooks: pre ... dropping grant` WARN log + counter increment via `Dispatcher.Stats().HostWidenDenied`). The model and the runtime caller cannot enable this — only the operator yaml can.
- **Caller-authoritative mode interaction**: when `LOOMCYCLE_HTTP_CALLER_AUTHORITATIVE=true`, a permitted hook STILL widens on top of the caller's authoritative list. Operator yaml is the floor for *behaviors* (including hook delegation), not just for the static host list.

#### Wire shape

A Pre-hook returns an optional `allow_hosts` field alongside the existing `input` / `deny`:

```json
{
  "input": {...},
  "deny": {"is_error": true, "text": "..."},
  "allow_hosts": ["acme.com", ".trusted-cdn.com"]
}
```

#### Matching semantics

Intentionally **stricter** than the operator allowlist:

- `"acme.com"` (no leading dot) → **exact hostname match only**. Won't widen `careers.acme.com`.
- `".acme.com"` (leading dot) → **suffix-match** (matches `acme.com` AND any subdomain). Symmetric with the operator-list shape.

This lets cautious hook authors be surgical ("approve only the literal URL the model asked about") while supporting the broader case via the leading-dot opt-in.

#### Composition

- Multiple permitted-owner hooks contributing `allow_hosts` in one chain → the dispatcher returns the **deduplicated UNION** (case-insensitive on hostname).
- A `deny` anywhere in the chain **discards all prior** `allow_hosts` grants (we don't carry policy widenings into a denied call — confused-deputy hardening).
- Order of `AllowHosts` in the outcome is first-seen across the Pre chain.

#### Audit event

The loop emits one `EventHostWidened` per dispatched call where widening fired:

```json
{
  "type": "host_widened",
  "host_widening": {
    "tool_call_id": "lc-0-0",
    "tool_name": "WebFetch",
    "url": "https://acme.com/careers/123",
    "hook_owner": "jobs-search-web",
    "hook_name": "url-gate",
    "hosts_added": ["acme.com"]
  }
}
```

Persisted to the `events` table via `makeRecordingEmit` like every other typed event. Operators audit confused-deputy patterns by joining on `tool_call_id` and comparing the requested URL's host to the granted `HostsAdded` — if they're always identical for one owner, the hook is probably echoing model input without independent validation.

Aggregate counters via `Dispatcher.Stats()`:

```go
type DispatcherStats struct {
    HostWidenPermitted int64 // grants honoured
    HostWidenDenied    int64 // grants dropped (owner not in permit list)
}
```

#### SECURITY — confused-deputy hazard

The Pre-hook's `tool_call.input` is **model-generated and untrusted**. A naive hook that echoes `input.url`'s hostname back as `allow_hosts` literally lets the model widen its own allowlist. **Validate independently** — against the user's own preferences, a per-tenant allowlist, a domain-reputation service, your own business rules. Never trust the URL the model is asking about as authority for whether the URL should be approved.

#### Known limitations (v1)

1. **Redirect to a new unknown host within a single fetch** is NOT re-validated by the hook. The extras attached pre-dispatch cover the entire tool call (initial URL + all redirects), so a redirect to a hostname the hook *did* approve up-front works. But a redirect to a brand-new host nobody approved fails. Practical workaround: hooks for redirect-heavy use cases (job boards proxied through ATS trackers) should approve the likely redirect targets too.
2. **Dial-time private-IP block is NOT bypassable.** Even if `allow_hosts` includes `localhost`, the host's resolved private IP is still blocked unless the operator separately opted in via `HTTPPrivateHostAllowlist`. This is a separate, orthogonal trust boundary — hooks widen at the hostname layer, never at the IP layer.
3. **Sub-agents do NOT inherit a parent's widening.** Per-tool-call scope means the grant evaporates the moment Execute() returns. If a sub-agent needs the same widening, the same hook needs to be registered against the sub-agent's name (via the hook's `agents:` glob).
4. **No server-side caching.** Every WebFetch to a hostname outside the static list triggers a fresh callback. Hooks should cache client-side if their decision is stable for the user/tenant.

References: `internal/hooks/`, `internal/api/http/hooks.go` (registration routes), `internal/loop/loop.go::dispatchOneTool` (chain invocation), `internal/config/config.go::HooksConfig` (operator opt-in shape), `internal/tools/builtin/httptool.go::hostAllowedExtras` (matcher).

## The `Interruption` tool — human-in-the-loop primitive (v0.8.16)

The human bridge in the v0.8.x substrate. Three ops:

```
Interruption.ask(question, options?, allow_other?, recommended?, context?, timeout_ms?, priority?)
  → blocks the loop; tool result carries the human's answer
    (with "other": true when it is not one of the options)
Interruption.notify(message, priority?)
  → fire-and-forget message
Interruption.cancel(interruption_id)
  → agent unblocks a previously-asked question it answered itself
```

### Recommended options

With `options`, `recommended` says how much the agent recommends each one: an object from the option's exact text to a level from 0.0 to 1.0.

```json
{"op": "ask",
 "question": "How should I handle the 47 drafts?",
 "options": ["Archive them", "Delete them", "Leave them"],
 "recommended": {"Archive them": 1.0, "Leave them": 0.7},
 "context": "All 47 have been idle since January; 3 have comments."}
```

- **Levels** are independent: several options may have one, and they need not add up to 1. An option with 0.0 or no level is unmarked, and a question with no levels looks and behaves as it did before.
- **A bad level is refused:** one below 0.0 or above 1.0, or one for text that is not exactly an option.
- **The Web UI** shows four bands: 0.9 and above is "Recommended" with a strong border and background, 0.5 up to 0.9 is "Acceptable" with a lighter one, above 0 up to 0.5 gets a faint border, and 0 is unmarked.
- **Display only.** A level never selects an answer, and a question nobody answers times out as before. The model chooses the level, so no policy may read it as an approval.

### Why "Interruption" not "Question"?

Generalises the previously-planned Question tool with a broader option set — v0.8.16 only writes `kind: question`, but the schema's `kind` column + the `_system/interrupts/*` channel namespace are forward-compatible for future `pause` / `wait_until` / `approval` kinds without reopening the design.

### Three delivery surfaces

Operator picks one via `interruption.backend:`:

| Backend | Where the human sees it | When to pick it |
|---|---|---|
| `webui` (default) | `/ui/interrupts` inbox in the embedded Web UI | Production. The cookie-authed session matches the run's `user_id`. |
| `mcp_server:<name>` | Consumer's own MCP server tool (`mcp__<name>__ask`) | When the consumer already runs an MCP server (e.g. jobs-search-agent's `/api/mcp`) and wants to integrate question rendering into its own UI. |
| `cli` | Local-dev stdin/stdout (operator runs a separate `loomcycle-interrupt-cli`-style script that subscribes to `_system/interrupts/pending` and posts the resolve endpoint) | Local development. |

The agent-facing tool surface is identical across all three; only the resolve path differs.

### Per-agent ACL

```yaml
agents:
  batch-processor:
    tools: [Read, Memory, Interruption, Context]
    interruption:
      enabled: true
      kinds: [question]      # v0.8.16 only value; future: "pause", "approval"
      max_pending: 1         # per-run cap; 0 = use operator default
```

Default-deny: missing the `interruption` block means every op returns `is_error` with a clear "not enabled" refusal. Same shape as `memory_scopes` / `agent_def_scopes` / `evaluation_scopes`.

### Operator config

```yaml
interruption:
  backend: webui                     # webui | mcp_server:<name> | cli
  default_timeout_ms: 3600000        # 1h — when an `ask` doesn't pass timeout_ms
  max_timeout_ms: 86400000           # 24h — hard ceiling
  max_pending_per_run: 10            # operator global cap; agent yaml narrows
  heartbeat_interval_ms: 30000       # how often the during-block heartbeat ticks
```

The during-block heartbeat is load-bearing — without it, a question that waits an hour gets reaped by the v0.5.0 sweeper (default `StaleAfter` 10 min, calibrated for tool-dispatch durations). The Interruption tool spawns a dedicated ticker that fires `Store.UpdateHeartbeat` directly while blocked.

### System channels

The signal flow rides on the v0.8.6 `_system/*` namespace — operator declares two channels in the top-level `channels:` block:

```yaml
channels:
  _system/interrupts/pending:
    scope: user
    semantic: broadcast
    publisher: system
    default_ttl: 3600
  _system/interrupts/resolved:
    scope: user
    semantic: broadcast
    publisher: system
    default_ttl: 86400
```

The Web UI inbox subscribes to `_system/interrupts/pending` via the existing Channel subscribe path. The resolve endpoint publishes to `_system/interrupts/resolved` so external dashboards / Slack bots can render the audit trail.

### Wire surface

| Endpoint | Purpose |
|---|---|
| `POST /v1/runs/{run_id}/interrupts/{interrupt_id}/resolve` | Submit an answer. Validates options (422: with options, the answer must be one of them unless the ask set `allow_other`, when any non-empty answer of at most 4000 characters is accepted), expiry (410), already-terminal (409). The same check runs on gRPC (`InvalidArgument`), MCP `interruption_resolve` and an A2A resume. |
| `GET /v1/runs/{run_id}/interrupts?status=<pending\|resolved\|...>` | List per-run interrupts (audit trail). |
| `GET /v1/users/{user_id}/interrupts?status=pending` | User-scoped inbox (drives the Web UI). |
| `mcp__loomcycle__interruption_resolve` | 21st LoomCycle MCP meta-tool. Lets an external orchestrator (Claude Code) act as the answerer for any pending interrupt. |

### Storage

New `interrupts` table (migration 0011). Columns: `interrupt_id`, `run_id`, `kind` (closed enum), `status` (`pending`/`resolved`/`declined`/`timed_out`/`cancelled`), `question`, `options` (JSON array), `allow_other` (migration 0146: an answer outside the options is accepted too), `recommended` (migration 0181: JSON object, option text to level; NULL = none), `context_data`, `priority`, `answer`, `answer_meta` (JSON; future-kind discriminated), timestamps, `resolved_by`, and denormalised `user_id` / `agent_id` / `agent_name` for the listing queries.

### SSE event

`EventInterruptionPending` (type `interruption_pending`) on the run's SSE stream with `interruption: {interrupt_id, kind, question, options, allow_other, recommended, context, priority, expires_at}` (`recommended` only when the ask gave levels). Web UI consumers use this for real-time modal rendering without a follow-up fetch; with `allow_other` they offer an "Other answer" box beside the options. gRPC clients get the same payload as `Event.interruption` (`InterruptionInfo`, field 27).

### Architecture references

- `internal/tools/builtin/interruption.go` — tool implementation (Bus.Wait blocking + heartbeat ticker + ACL gate)
- `internal/api/http/server.go::handleResolveInterrupt` — resolve endpoint
- `internal/api/mcp/handlers.go::handleInterruptionResolve` — 21st MCP meta-tool

## The `Decision` tool — typed questions for a decision model

`Decision` asks a decision model typed questions about a JSON `state` and returns each answer with probabilities instead of text. It suits routing, gating, ranking and grading text the agent already has. It does not reason, look things up or write.

- **Grant:** list `Decision` in the agent's `tools:`. It needs a top-level `decision:` block; without one the tool is not offered, and `loomcycle validate` warns for each agent that lists it.
- **Input:** `{model?, state, questions}`. Each question is `{type, instructions, criteria?}` with `type` one of `choice`, `noul` (yes or no) or `score`.
- **Output:** `{model, provider, served_model, answers, usage}`. Each answer is the model's own, unchanged.
- **Limits:** 1 to 64 questions per call, 2 to 26 options. The request is never shortened for you.
- **Probabilities are not calibrated.** Compare options within one answer.
- **Cost:** the call's tokens are charged to the run.
- **Per-agent narrowing:** an agent's own `decision: {default, models}` block can narrow which models it may ask.
- Agents read the format and worked examples through `Context op=help topic=Decision`.

The full guide, including the HTTP, gRPC and MCP surfaces, the error codes and billing, is [`docs/DECISION-MODELS.md`](DECISION-MODELS.md).
