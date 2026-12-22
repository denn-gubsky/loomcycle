# Access control

[All configuration pages](../CONFIGURATION.md)

## Config-declared access control (RFC EY)

The three blocks, as a tenant `acme` might declare them:

```yaml
acls:
  support-tier-1:
    description: Support staff
    rules:
      - { effect: allow, actions: [run],       resources: ["agent:chat/*", "agent:support/**"] }
      - { effect: allow, actions: [read],      resources: ["agent:*"] }   # the library is read whole
      - { effect: allow, actions: [read],      resources: ["volume:shared-ro"] }
      - { effect: deny,  actions: [invoke],    resources: ["tool:Workspace"] }
      - { effect: deny,  actions: [run],       resources: ["agent:admin/**"] }
groups:
  support:
    tenant: acme
    members: [alice, bob]
    groups: [support-contractors]
  support-contractors:
    tenant: acme
    members: [carol]
acl_bindings:
  - { acl: support-tier-1, group: support, tenant: acme }
```

### A tenant's own mode (`acl_modes:`)

`LOOMCYCLE_ACL` sets the mode for the whole deployment. `acl_modes:` raises it for the tenants it names (RFC EZ P5), so tenants can move to `enforce` one at a time before the operator sets `enforce` everywhere:

```yaml
acl_modes:
  acme: enforce      # acme's requests and runs are decided by the engine
  beta: compat       # under LOOMCYCLE_ACL=shadow: beta's explicit denies hold
# every other tenant, and the legacy token and open mode (no tenant): LOOMCYCLE_ACL
```

- **Only stricter.** The modes are ordered by what they refuse: `shadow` < `compat` < `enforce`. Shadow comes first because it enforces no deny (it only logs one), while compat honours every explicit deny. An entry may only raise a tenant above `LOOMCYCLE_ACL`. One below it fails the load, so `loomcycle validate` and a reload refuse it too:
  - under `compat`, a tenant may go to `enforce`;
  - under `shadow`, a tenant may go to `compat` or `enforce`;
  - under `enforce`, every tenant is `enforce`.

  A tenant never loses an explicit deny through this map. An empty tenant id or an unknown mode is refused too.
- **Whose tenant.** Requests are decided under the mode of their principal's tenant, on HTTP, MCP (`/v1/_mcp`) and gRPC. A run that outlives its request is decided under the mode of the tenant its start recorded: a resumed or queued run, and a schedule, webhook or A2A fire. An admin is held to its own tenant's mode, not to the tenant it focuses with `?tenant=`. The legacy `LOOMCYCLE_AUTH_TOKEN` and open mode have no tenant, so they keep `LOOMCYCLE_ACL`.
- **Reading it.** `GET /v1/_me` reports `acl_mode` for the caller's tenant, and the Access console shows the same. The map is read from the live config, so a config reload applies it on the next request.
- **Audit.** A tenant above `compat` makes the store-backed audit stream mandatory, as `LOOMCYCLE_ACL` above `compat` does (below).

### One subtree for one group (`except_groups`, RFC HT)

A `tenant_wide` or `group` binding may name the groups it does not apply to. Bound tenant-wide, a list that only denies then keeps one part of the tree for one group. A worked example, from the group to a website that manages it, is in [One subtree for one group: a worked example](../RESTRICTED-SUBTREE.md).

```yaml
acls:
  restricted:
    description: Only restricted-readers reach /kb/restricted
    rules:
      - { effect: deny, actions: [read, write, delete], resources: ["document:tenant:/kb/restricted/**"] }
groups:
  restricted-readers:
    tenant: acme
    members: [dana]
acl_bindings:
  - { acl: restricted, tenant_wide: true, tenant: acme, except_groups: [restricted-readers] }
```

- **It fails closed.** Every member of `acme` outside `restricted-readers` is denied, a user an operator creates by hand or any gate provisions later included, until someone adds them to the group. Membership counts through nesting: a member of a group nested in `restricted-readers` is exempt too.
- **Deny `write` and `delete` too.** A document is readable only when every Path name it is filed under allows the read, so moving or removing a name (Path `mv`, `rm`) and naming the document elsewhere (Document `set_path`) ask `read` on it as well as `write` or `delete`: a deny on `read` alone is not lifted by moving the name out of the subtree. Without `write` and `delete` in the list, a member outside the group may still change or delete what it cannot read.
- **The group must exist.** Each `except_groups` name must be a group the tenant has, stored or config-declared, when a binding is written (`400 except_group_not_found`): create the group first. A yaml binding naming a group no yaml group of its tenant declares loads with a warning, since the store may hold that group. A name left dangling (a group deleted since, which takes its members with it, or a row written before this rule) exempts nobody, and `POST /v1/_authz/explain` flags it to a caller who may read lists (`dangling_exemptions`). Recreating a deleted group restores no exemption by itself: adding members to it asks the retire question below.
- **Only a list that only denies.** An exemption can only lift refusals an operator made liftable, never withhold or hand out a grant. A binding with `except_groups` on a list holding an allow rule is refused (`400 exemption_on_allow_list`; a yaml one fails the load), and a list that such a binding names may not gain an allow rule (`409 list_has_exemptions`, on `create`, `update` and `put`, whether the binding is stored or in yaml; for a shared-tenant list, a binding in any tenant counts). If a list holds an allow anyway (a yaml list edited after a stored binding was written, a restored snapshot), the exemption is void when the rules are evaluated: the binding applies to everyone, and explain marks it `void`.
- **Where it is allowed.** On a `tenant_wide` or `group` binding only; a `user` or `token` binding is retired instead, and a built-in baseline takes none. At most 16 names, each a valid group name.
- **Joining the group is lifting the list.** Adding a user or a group to `restricted-readers`, or to a group nested in it, asks `retire def:acl/restricted` of the caller, as removing a member from a group that carries a list does (`403 acl_denied`). Setting `external_id` on such a group asks the same, and so does issuing an invite (`POST /v1/_authgate/{gate}/invites`) whose `groups` name it. The steps no operator stands behind — an identity provider's group sync, SCIM and an invite's redemption — leave the user out of such a group when the list is locked against retiring (audited `auth_join_kept_out_locked`; the rest of the sync or redemption goes on), and add them otherwise. A sync never creates a group under a name an exemption lists, locked or not, and does not join the user to it (audited `auth_exempt_group_not_provisioned`), so a user who can sway the provider cannot claim a name no group holds. A user joining a gate's floor groups (`new_user.groups`) is not asked: the floor is the operator's config, and a load warns, as a stored binding create audits (`binding_exempts_floor_group`), when an exemption names a floor group, which would exempt every new user.
- **Locking the list.** A tenant operator's baseline allows `retire def:acl/restricted`, so until the list is locked any tenant operator may add members. The lock is a deny on that question; put it in a second list bound tenant-wide with no exemption (`deny retire` on `def:acl/restricted` and on the lock list itself). A lock rule inside `restricted` binds only those the exempting binding applies to, so a tenant operator who is in `restricted-readers` could still add others. An admin is not held by a lock.
- **Under `shadow` no deny is enforced**, with or without an exemption: the read is admitted and the deny is only recorded as a divergence. Use `compat` or `enforce` where the subtree must stay closed.
- **The rest of the scope.** A member denied part of the tenant document scope loses the ops that read the scope without naming a document (`graph_recall`, `list_facts`, `query_chunks`, `backlinks`, `related`, …) on the whole scope, as with any partial deny; `search`, `query_documents` and Path `ls` leave the denied documents out instead. `query_chunks` with a `document_id` and no `sql` (a document's chunk list, as the document viewer loads it) names its document, so it is asked about that document as `get_document` is: it opens for a readable document and is refused for a denied one.
- **Reading it.** To a caller who may read lists, explain lists the bindings an exemption took off the subject as `exempted_bindings`, each with the group that exempted it, and shows each applied binding's `except_groups`; any other caller (a member explaining themself) gets the same decision without either, since the names say who may pass the deny. `simulate` takes `except_groups` on a draft binding and holds it to the allow-rule refusals a write gets (`exemption_on_allow_list`, `list_has_exemptions`); a name no group has is not refused there, and exempts nobody in the answer. The bindings list and a snapshot carry `except_groups`, and the audit record of a binding write (`binding_written`) names them. A binding with none has no `except_groups` key.

### Which agents a run may spawn (`spawn agent:`)

A run that holds the `Agent` tool may spawn any registered agent. The child runs with its own definition's tools, memory, skills and definition rights, which may be wider than its parent's. It takes from the parent, as a narrowing, only the host list, crypto scopes, git remote, workspace, tool modes, fan-out limit and access rules, and the volumes when the parent has any. So an agent that reads untrusted text (the `chat` bundle reads the web) can reach every stronger agent you register.

The bound is an access rule. `spawn agent:<child>` is asked before each child starts, in every mode (`compat` honours an explicit deny). A rule's `when.agent` names the parent:

```yaml
acls:
  chat-spawn:
    description: The chat agents spawn no other agent
    rules:
      - { effect: deny, actions: [spawn], resources: ["agent:*"], when: { agent: "chat/*" } }
acl_bindings:
  - { acl: chat-spawn, tenant_wide: true, tenant: acme }
```

- **Deny only what they must not reach** with a narrower resource, for example `agent:agent/**` for the `agent-teams` bundle's agents. An allow cannot carve an exception out of a deny: an explicit deny always wins.
- **A rule binds a caller.** Bind the list tenant-wide, or to the users and groups whose runs it should hold. The rules of the caller who started a run bind every sub-agent in its tree. Open mode has no caller, so no rule applies there: set a token.

**On the definition: `spawn:`** (RFC HV). An agent's own `spawn:` list bounds its `Agent` tool without a rule, so it holds in open mode too and sits beside the agent it is about. Set it in the operator yaml `agents:` map or a definition overlay (AgentDef create or fork); it is not a markdown frontmatter key:

```yaml
agents:
  chat/medium:
    tools: [Agent]
    spawn: [chat/*]          # may start chat/local and chat/local-small; nothing else
  orchestrator:
    spawn: [worker/*, reviewer, -worker/admin]
  leaf:
    spawn: []                # keeps Agent for poll and cancel; starts no child
```

- **Unset is any agent**, as before the field. The list is checked before the access rules; both must allow a child.
- **The `chat` bundle** sets `spawn: [chat/*]` on `chat/medium`, `chat/local` and `chat/local-small`: they hand work to each other and reach no other agent. Re-declare `spawn` on them in an operator overlay to widen it (last layer wins per field).
- **Each agent's own list.** A child is bound by its own `spawn:`, not its parent's. A team walk's members are the team definition's, not bound by the list of the run that starts the walk; `run team:<name>` bounds that.
- **A team authored inside a run** (TeamDef create or fork) by an agent with a `spawn:` list may name only members that list allows: each state's `agent`, `agents` and `consolidator`, and each starter's fan-out agent. The team's own `./x` agents are exempt. A fork is judged on the team it would store, so it may not keep a member outside the list either. The refusal names the state and the agent (`verify` reports it as `spawn_authority`). A team an operator writes, and `TeamDef op=run`, are not affected.
- **Entries** are agent names or `/`-globs (`*` one segment, `**` any number). A `-pattern` entry denies and beats every allow entry. A list of deny entries alone allows nothing; this differs from `skills:`, where a deny-only list allows every skill it does not deny. `[]` starts no child, and the tool keeps `poll` and `cancel`.
- **Where it holds:** `spawn`, each `parallel_spawn` index (a forbidden index fails alone), a resident `open` and a code agent's `Agent.<op>`. It is matched against the name the child runs under (a team-local `./x` is resolved first), before the access rules are asked and before the child's row exists.
- **A refused child** is the tool error `agent_spawn_refused` on the parent's transcript. It names the child and the parent, never the list. It writes no audit record.
- **An agent authored inside a run** (AgentDef create or fork) may not start more agents than its author may. An author bound by a list grants only a list within it (each allow entry within one of its own, every deny entry of its own kept), and may not leave `spawn` unset, since unset is any agent. This holds for a fork too, even one that only rewrites the prompt: a fork that would keep a list wider than the author's, or keep it unset, is refused, not narrowed; the author sends a `spawn` list within its own. An author with no list may write any list, or none, and its fork keeps the lineage's list. An operator, and a member authoring outside a run, are not held to it.
- **Checks:** a malformed entry fails config load and AgentDef create or fork. An entry that matches no agent the config declares is a `loomcycle validate` advisory, since the agent may be registered later. Not per-run overridable. Authority, not content: not part of `content_sha256`. `Context op=permissions` reports the list, or `unbounded`.
- **Lending a credential** (RFC IK). The list also bounds which children an agent lends its agent-scope credentials to (a stored credential's `lend_to`): in a run with no user scope, only a child the list allows records a lend at its start, and an agent with no list lends to no one. See [`CREDENTIALS.md`](../CREDENTIALS.md#lending-an-agents-credential-to-the-children-it-starts--lend_to-rfc-ik).

## Managing groups, ACL lists and bindings

The access-control management surface (the `LOOMCYCLE_ACL` row above lists its routes) is served on four transports through one implementation: the HTTP routes, the gRPC `GroupDef` / `AclDef` / `AclBinding` / `Authz` RPCs, the MCP meta-tools `groupdef` / `acldef` / `aclbinding` / `authz`, and the `loomcycle acl` CLI. The twins take the route's JSON body plus `op` (and an admin's `tenant` focus) and answer with the route's JSON body; every gate — tenant confinement, the tenant-operator floor for management, each op's own access-control question, the list lock on bindings, groups and memberships, audit and cross-replica invalidation — is held by that implementation, so no transport can reach the logic around it, and none of it is reachable from inside a run.

| Family | Ops (twins) | HTTP |
|---|---|---|
| groups | `list`, `get`, `effective`, `create`, `delete`, `add_member`, `remove_member` | `/v1/_groups`, `/v1/_groups/{name}`, `/v1/_groups/{name}/effective`, `/v1/_groups/{name}/members[/{kind}/{id}]` |
| lists | `create`, `update`, `put`, `get`, `list`, `retire`, `validate`, `catalog`, `names` | `POST /v1/_acldef`, `GET /v1/_acldef/names` |
| bindings | `list`, `create`, `delete` | `/v1/_aclbinding`, `/v1/_aclbinding/{id}` |
| questions | `evaluation`, `evaluations`, `explain`, `simulate` | `POST /v1/_authz/*` |

- **`GET /v1/_groups/{name}/effective`** returns every user the group holds, through the groups nested in it at any depth, config-declared members included: `{"group", "users": [...], "groups": [nested groups walked]}`.
- **Config-declared entries are listed.** The list of ACL lists (and `names`, and `get`), of groups and of bindings include what `acls:` / `groups:` / `acl_bindings:` declare, each marked `"source": "config"` and read-only (a stored row carries no `source`). A config list is shown only where a binding would resolve to it: a live stored list of the same name — in the tenant or the shared tenant — shadows it, as the resolver does. A config group whose name the store also has is shown as the stored row; the resolver unions the two groups' members.
- **A binding that could never be in force is refused** (`400 acl_binding_invalid`): one to a list no layer has (not stored live in the tenant or the shared tenant, not declared in config; a retired list and a built-in name count as missing), and one whose `expires_at` has already passed. `"expires_at": ""` means no expiry.
- **A group synced from an identity provider** (`external_id` set) is read-only here: a member add or remove, and an upsert over the group, are refused with `409 group_external`; manage its members at the provider.
- **A manager group is named as one** (RFC HT). The groups `list` and `get` carry `manager_of_gates` on a group a password gate lists in `manager_groups`: the gate names, sorted, read from the live gate settings (absent when no gate lists it). While it is listed, binding a list to the group, nesting it either way or giving it an `external_id` is refused (`409 group_is_manager_group`); the Web UI uses the field to say so before the write.
- **Unset times are omitted.** A live list has no `retired_at`; a binding with no expiry has no `expires_at` (they used to read `0001-01-01T00:00:00Z`).
- `GET /v1/_me` reports `acl_mode` in open mode too.
- **Erasure does not reach exported trace spans.** A span already exported to a tracing backend stays there for that backend's retention; nothing loomcycle runs can delete it. A span names its user only by `loomcycle.user_hash` (unless `LOOMCYCLE_OTEL_RAW_USER_ID=1`, or no `LOOMCYCLE_SECRET_KEY` is set) and carries no content; `loomcycle otel user-hash <tenant> <user>` prints the hash to search the backend for. See [Users on spans](observability.md#users-on-spans).
- **Subject erasure removes a user's memberships, bindings and member tokens.** `GET /v1/_erasure` (and the `erasure` MCP tool / gRPC twin) counts them in `tier2_uncovered` as `acl_memberships`, `acl_bindings`, `operator_tokens` and `acl_token_bindings` — retired bindings included, since they still name the user — and names them in the structured `access` field: `{groups, lists, tokens: [{def_id, name}]}` (never a bearer); a note says the same in prose. A live `POST /v1/_erasure` first revokes the user's member tokens — the ones user delete/disable retire — so the bearer stops authenticating at once on every replica, then deletes the memberships, the user's bindings and the bindings to its revoked tokens in one transaction, bumps the tenant's `acl_version`, drops the cached sets on every replica and records `subject_access_erased` in the audit log, as a management write does; `access` names what went. A dry run revokes and writes nothing and names what would go. A token holding `substrate:tenant` or `substrate:admin` that shares the subject is a role, not the member's credential: it is left, and named under `retained.operator_tokens_privileged` — retire it with `operatortokendef`. Revoked token rows are retired, not deleted (`retained.operator_token_rows`). The groups and lists themselves and group-kind bindings stay. Memberships and bindings declared in `groups:` / `acl_bindings:` cannot be erased from the store: they are listed in the report's notes and in the result's `retained.access_control_config` — remove them from the config file. Every live erasure, over HTTP, gRPC or MCP, writes the `erase_intent` / `erase_result` audit pair, and is refused (HTTP 503, gRPC `Unavailable`, an MCP tool error) when the intent cannot be recorded. A live erasure also **ends the account**, before the tokens: the user's app sign-ins end and their access tokens retire, then every sign-in row is deleted — login identities (e-mail, issuer, external subject), password, TOTP and recovery codes, passkeys and passkey ceremonies, Web UI sessions, approved device logins, invites and resets naming the user, identity-link logins, app sign-ins (refresh families, refresh tokens, authorization codes) and SCIM resources and memberships — counted per family as `sign_in_*` in the report's `tier2_uncovered`, in a dry run and in the result's `deleted`, and so in the `erase_result` audit record. The user record is **kept as a tombstone** (`account`: 1 when this erasure made it): display name cleared, status `disabled`, `erased_at` set; subject id, tenant, access mode and creation time stay, so the id is never registered again and audit records keep a referent. A tombstone cannot sign in through any gate (a principal declared under `principals:` with the same tenant and subject is a config bearer, not a sign-in of the account: it still authenticates, and the erasure names it under `retained.config_principal` — remove it from the config), be re-enabled, renamed or deleted (`PATCH`/`DELETE /v1/_users/{subject}` answer `409 user_erased`), take a login from an invite, or be created again (`POST /v1/_users` conflicts). The user record and the users list carry `erased_at` for a tombstone (the Web UI shows it as erased, with no edit or delete), a snapshot carries it and restores the row as a tombstone (a snapshot that has a user erased while the target has it live keeps the live row and warns: run the erasure there), and re-enabling any disabled user also ends app sign-ins left live. `retained` names the tombstone (`account_tombstone`), the removal-policy record the sweeper keeps (`auth_removal_record`), and the person's account at an external identity provider (`identity_provider_accounts`), which this deployment cannot reach.
- **Removing a user ends their live runs.** A user delete (`DELETE /v1/_users/{subject}`), a disable (`PATCH` with `status: disabled`, a gate's or SCIM's removal, the removal policy) and a live erasure cancel every running, queued, parked or paused run of that user in that tenant, through the cancel registry and the cluster cancel coordinator (sub-agents go with their parent; a row no loop holds is ended in the store), with the stop reason `owner removed: user deleted`, `owner removed: user disabled` or `owner removed: user erased`, and record a `user_runs_cancelled` audit event naming the run ids. The disable's `PATCH` answer carries `runs_cancelled`; so does the erasure result (a dry run: how many it would cancel). A run started or resumed for a removed user (a schedule, a webhook, a surface start, a paused run restored from a snapshot) checks its owner once it is registered and ends the same way, before any model call; a paused run whose owner cannot be read stays paused. Re-enabling restarts nothing. Another tenant's runs under the same subject are never matched. A team walk (including a schedule's or webhook's `delivery: team`) and every sub-agent spawn for a removed user are refused, an admin or legacy token naming that `user_id` included. A delete that could not end every run answers `500 run_cancel_failed` (the user is deleted): retry the `DELETE`, which ends them even though the row is gone and answers `404 user_not_found` once they are. The gRPC `ErasureExecuteResponse` does not carry `runs_cancelled` yet.

### Exemptions on a binding (`except_groups`)

`POST /v1/_aclbinding` (and the `aclbinding` twins' `create`, `loomcycle acl bindings create --except-groups g1,g2`) takes `except_groups`, the groups a `tenant` or `group` binding does not apply to; the bindings list returns it, and leaves the key out of a binding that has none. Each name must be a group the tenant has, stored or config-declared (`400 except_group_not_found`). A binding with one is refused on a list holding an allow rule (`400 exemption_on_allow_list`), and such a list may not gain an allow rule while the binding is live (`409 list_has_exemptions`). Adding a member to a group an exemption names, or to a group nested in one, asks `retire def:acl/<list>` of every list it exempts the member from, and so does issuing an invite whose `groups` name such a group (a gate's floor groups excepted). `POST /v1/_authz/explain` shows, to a caller who may read lists, the bindings an exemption took off the subject (`exempted_bindings`), each applied binding's `except_groups`, and the names no group has (`dangling_exemptions`); another caller gets the decision without them. `simulate` takes `except_groups` on a draft binding. The rules and a worked example are in [One subtree for one group](#one-subtree-for-one-group-except_groups-rfc-ht).
