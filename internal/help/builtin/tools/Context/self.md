---
name: Context/self
description: "Context op=self — your identity (agent, run, user, tenant), model, the scope values each of your tools grants, volumes, network allowlist, context-window usage and turns left."
---
`self` describes you and your run in one call. Call it before choosing a
`scope` for Memory, Path, Document, History or any other scoped tool: the
`scopes` block says which values this run may use and, for the rest, the exact
refusal you would get. Guessing a scope costs a failed call; this costs none.

## Arguments

None besides `op`.

## Returns

Always present:

- `agent_name`, `agent_id`, `run_id`, `user_id`, `tenant_id`, `user_tier`,
  `agent_def_id` — who you are. `agent_name`, `user_id` and `tenant_id` are
  what the `agent`, `user` and `tenant` scopes resolve to. Pass `run_id` to
  another agent (for example in a Channel message) when it needs to refer to
  this run.
- `provider`, `model` — the model you are running on right now.
- `operator_authored` — `true` when a person wrote your definition, `false`
  when an agent wrote it at runtime.
- `volumes` (with `bindings: [{name, mode, default}]` and a
  `path_convention`) — or `filesystem: "none ..."` when no volume is bound, in
  which case Read/Write/Edit/Glob/Grep will refuse. A volume is named,
  never located: pass paths relative to it (`src/main.go`) and pick it with
  the `volume` argument.
- `webhooks` — the names of the outbound webhooks your Webhook tool may
  call, `[]` for none. `Webhook` `list` describes each one; a name not here
  is refused.

Present when they apply:

- `scopes` — per scoped tool, a list of fields, each
  `{applies?, granted: [scopes], refused: {scope: reason}}`. Memory has two
  entries: the first covers its ordinary operations, the second (with
  `applies: "sql_* ops"`) its SQL operations, which have a separate grant.
- `network` — `{allowed_hosts, source}`: the hosts HTTP, WebFetch and
  WebSearch may reach. An empty list means no web access.
- `sampling`, `max_context_tokens`, `compaction`, `context_policy` — the
  generation and context settings in effect. `context_policy.evict` — even
  empty, `{}` — means your settings allow evicting tool results; its `apply`
  (`deferred` or `now`) says when an eviction takes effect, and is absent when
  the runtime picks by provider. A stateful run or a code agent can show it
  and still be refused: `eviction` below is what says you can.
- `eviction` — `{evicted_results, evicted_chars, pending_results,
  evictable_chars}`: what `evict` has taken out so far, what is still waiting,
  and how much tool-result text is left to evict. Present only on a run that can
  use `evict`.
- `loaded_skills` — `[{name, chars, unload_pending?}]`: the skills whose text
  is in your context now, loaded with `Skill op=invoke`. `Skill op=unload`
  takes one out. Absent when none is loaded.
- `tool_choice` — `{mode, name?, until, in_effect, enforced}`: your next
  reply must call the tool `name` (mode `tool`), must call some tool
  (`required`), or may call none (`none`). `in_effect: false` means it has run
  its course and you are free to choose; `enforced: false` means your model is
  only asked, not held to it.
- `output_format` — `{type, name, schema, enforcement}`: the JSON Schema your
  final answer must follow. `enforcement` is `native` or `grammar` when the
  model is held to it, `prompt` when it is only asked for — then your answer
  is not checked, so follow the schema exactly and add nothing around it.
- `context` — `{used_tokens, max_tokens?, used_pct?}` as of your last
  completed turn. Absent before your first turn completes.
- `iterations_used`, `iterations_remaining`, `iterations_unbounded` — how
  many turns this run has taken (counting the current one) and how many it
  has left before it ends with `max_iterations`. When `iterations_unbounded`
  is `true` there is no turn limit to plan against and `iterations_remaining`
  is absent. If your last turn calls tools, you get one more turn to read
  their results, with tools disabled — answer in it; nothing you call there
  runs.
- `run_budget` — `{budget_ms, used_ms, waited_ms, remaining_ms,
  wall_limit_ms, wall_elapsed_ms}` for a code agent, whose run is bounded by
  a time budget rather than by turns. Only active time counts against the
  budget: `waited_ms` — time spent waiting on sub-agents, a team run, a
  channel or an answer — is reported but never spent. Waiting does count
  against `wall_limit_ms`, how long the run may live in all;
  `wall_elapsed_ms` is how long it has lived so far.
- `context_distill_declined` — `{mode, reason, message?}` when an attempt to
  compact did nothing. **If it is present, calling `compact` again will not
  help**; report the reason instead.
- `statement_methods` — what your definition grants for document
  statements: `rule` / `extractor`, the methods you may stamp on the relations
  you write (`method: rule:<name>`; a code agent only); `judge`; `link`, your
  tenant-scope `link_chunks` is asserted rather than filed for review;
  `remember`, you may call Document `remember`. Absent means none.
- `deprecations` — `[{name, replacement}]`: each tool or field your
  definition names that v1.172.0 removed (`Bash`, `Bashbox`,
  `shell_credentials`) and what replaces it. You were not given it: use the
  replacement (usually the `Workspace` tool) where you hold it. Absent means
  none.
- `self_names` — the names the end-user declared for themselves.
- `git_author` — `{name, email, source}`: who a commit you make with the Git
  tool or a git workspace would name as its author, when the operator set
  `git.author.mode: user` and your run acts for its user. `source` is
  `verified` (an address a sign-in gate verified) or `fallback`. Absent when
  your commits would name the operator's identity.
- `principal` — the credential this run acts under: `tenant_id`, `subject`,
  `scopes`, `is_admin`, `legacy`, `token_def_id`, `token_suffix`. Never the
  token itself. When `is_admin` is true inside a run, `admin_in_run: false`
  says the admin's reach does not apply here: you read and change your own
  tenant's definitions (and read the shared ones), like any tenant's run.
- `identity` — the person this run acts for, as the deployment knows them:
  `tenant_id`, `subject`, and from their user record `display_name`,
  `access_mode`, `status` and `created_at` (absent when there is no record,
  as for an operator token or a credential of another tenant); `guest` —
  `{home_tenant, home_subject, expires_at?}` when the person is a user of
  another tenant admitted to this one, and you work in this tenant only:
  nothing of their home tenant is reachable; `groups` — each `{name, via, description?,
  external_id?}`, where `via` is `direct` or the group through which they are
  a member; and `acl` — `{mode, version, baseline, lists, missing_acls,
  removed_tools}`, where each of `lists` is `{name, version, bound_to: {kind,
  id?}}`, the access list that applies and what it is bound to (the user, a
  group, their token, or the whole tenant). `auth` — how they signed in:
  `{gate, amr, auth_time}` for a browser sign-in, `{gate}` for a token a sign-in
  gate issued; absent for an operator token. `identities` — the sign-in
  accounts linked to them, each `{gate, email_verified, email?,
  last_login_at?}`; `email` appears only when the gate verified it. Absent
  when the run acts for nobody.
- `loomcycle` (`version`, `commit`, `build_time`) and `server`
  (`listen_addr`, `url`).

## A pending account

When `identity.status` is `pending`, an operator has not approved this person
yet (`status_note` says so too). Treat it as a hard stop, not a hint:

- Tell the user, plainly, that their account is waiting for approval.
- Do not carry out the task: no sub-agents, no writes to memory or documents,
  no messages or calls that act for them.
- Answering what they ask about the account itself is fine. Do not suggest a
  way around the approval.

Approval happens outside the run; ask `self` again in a later run rather than
retrying now.

## Errors

None in practice: this op reads only your own run.

## Examples

Check your identity and your scope grants:

```json
{"op": "self"}
```

```json result
{"agent_name": "researcher", "agent_id": "a_9f2c41d07be35a18", "run_id": "r_4e8b1c9a2f7d6035",
 "user_id": "u_1024", "tenant_id": "acme", "user_tier": "pro", "agent_def_id": "",
 "provider": "anthropic", "model": "claude-sonnet-4-5", "operator_authored": true,
 "scopes": {"Memory": [
   {"granted": ["agent", "user"], "refused": {"tenant": "Memory tool: scope \"tenant\" not in this agent's memory_scopes [agent user]"}},
   {"applies": "sql_* ops", "granted": [], "refused": {"agent": "...", "user": "...", "tenant": "..."}}]},
 "filesystem": "none — no volume bound; ...",
 "context": {"used_tokens": 18400, "max_tokens": 200000, "used_pct": 9}}
```
