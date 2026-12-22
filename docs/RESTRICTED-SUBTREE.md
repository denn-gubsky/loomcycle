# One subtree for one group: a worked example

This guide keeps one part of a tenant's knowledge base, `/kb/restricted/`, readable by one group only, lets a website move people in and out of that group, and shows how to check the result. It is the procedure; the reference is in [CONFIGURATION](configuration/access-control.md#one-subtree-for-one-group-except_groups-rfc-ht) (access control, and the password gate's [`manager_groups`](configuration/password-gate.md#groups-a-website-may-give--manager_groups-rfc-ht)) and [SECURITY](../SECURITY.md). The design is RFC HT.

The requests and answers below were run against a build of `main`, with the names changed to `acme`, `kb-restricted` and `kb-restricted-readers`. Answers are shortened to the fields that matter.

## What you build

| Piece | Does |
|---|---|
| Rule list `kb-restricted` | Denies `read`, `write` and `delete` on `document:tenant:/kb/restricted/**`. Holds no allow rule. |
| A tenant-wide binding of it, `except_groups: [kb-restricted-readers]` | Applies the list to every member of `acme` except the group's members. |
| Rule list `kb-restricted-lock`, bound tenant-wide with no exemption | Denies retiring either list, so no tenant operator can lift the deny or add members to the group. |
| Password gate `staff` with `manager_groups: [kb-restricted-readers]` | Lets the website's `auth:manage` token give and take the group. |

Before you start:

- **Mode.** `LOOMCYCLE_ACL` must be `compat` (the default) or `enforce`, or `acl_modes:` must raise the tenant to one of them. Under `shadow` no deny is enforced (see [Modes](#modes)).
- **Documents** need SQL Memory (on by default with a SQLite store).
- **The API steps** use a tenant operator's token (`substrate:tenant` in `acme`). An admin may do the same with `?tenant=acme`.
- **A password gate** needs `LOOMCYCLE_SECRET_KEY` and `LOOMCYCLE_PUBLIC_URL`, and turns on the store-backed audit stream.

## 1. Create the group

An exemption may only name a group the tenant has, so the group comes first. Create it as a stored group:

```http
POST /v1/_groups
{"name": "kb-restricted-readers", "description": "May read /kb/restricted"}
```

A group declared only in yaml `groups:` is enough for the exemption, but the gate's manager routes (step 5) look only at stored groups and answer a yaml-only group with `404 group_not_found`. If a website will manage the group, keep it in the store and keep its members out of yaml.

The groups an invite names must exist too, the gate's floor groups included: an invite naming `everyone` in a tenant with no such group is `400 unknown_group`.

## 2. Write a list that only denies

In yaml:

```yaml
acls:
  kb-restricted:
    description: Only kb-restricted-readers reach /kb/restricted
    rules:
      - { effect: deny, actions: [read, write, delete], resources: ["document:tenant:/kb/restricted/**"] }
```

Or through the API (also the `acldef` MCP tool, the gRPC `AclDef` RPC and `loomcycle acl`):

```http
POST /v1/_acldef
{"op": "create", "name": "kb-restricted", "description": "Only kb-restricted-readers reach /kb/restricted",
 "rules": [{"effect": "deny", "actions": ["read", "write", "delete"], "resources": ["document:tenant:/kb/restricted/**"]}]}
```

**Deny `write` and `delete` as well as `read`.** The deny on `read` is what hides the documents, and it holds on its own. A document is governed by its Path names: it is readable only when every name it is filed under allows the read. So every way of taking a name away asks `read` on that name first, and a member outside the group cannot lift the deny by moving the name out of the subtree, removing it, or naming the document somewhere else:

```text
Path mv: the caller's access-control rules do not allow read on document:tenant:/kb/restricted/plan
Path rm: the caller's access-control rules do not allow read on document:tenant:/kb/restricted/plan
Document set_path: the caller's access-control rules do not allow read on document:tenant:/kb/restricted/plan
```

A name that does not exist under the subtree is refused the same way, so these answers do not say whether a hidden name exists.

`write` and `delete` are denied for a different reason: without them a member outside the group can still change or delete what it cannot read, by a document or chunk id it learned earlier, and can file new documents under the subtree. With both in the list, `create_document` under the subtree, the chunk writes and `delete_document` are refused too.

**Hold no allow rule in this list.** An exemption only lifts refusals an operator made liftable; it never hands out a grant. So a binding with `except_groups` is accepted only on a list with no allow rule, and such a list may not gain one:

```http
POST /v1/_aclbinding  {"acl": "kb-mixed", "subject_kind": "tenant", "except_groups": ["kb-restricted-readers"]}
→ 400 {"code": "exemption_on_allow_list", "error": "list \"kb-mixed\" holds an allow rule: except_groups is allowed only on a binding of a list that only denies"}

POST /v1/_acldef  {"op": "update", "name": "kb-restricted", "rules": [ …the deny…, {"effect": "allow", …} ]}
→ 409 {"code": "list_has_exemptions", "error": "list \"kb-restricted\" is bound with except_groups (aclb_…): it may hold only deny rules; retire those bindings first"}
```

In yaml, an exemption on a list holding an allow fails the load. If a list gains an allow anyway (a yaml list edited after a stored binding was written, a restored snapshot), the exemption is void: the binding applies to everyone and `explain` marks it `void`.

## 3. Bind it tenant-wide with the exemption

In yaml:

```yaml
acl_bindings:
  - { acl: kb-restricted, tenant_wide: true, tenant: acme, except_groups: [kb-restricted-readers] }
```

Or:

```http
POST /v1/_aclbinding
{"acl": "kb-restricted", "subject_kind": "tenant", "except_groups": ["kb-restricted-readers"]}
→ 201 {"binding_id": "aclb_…", "acl": "kb-restricted", "subject_kind": "tenant", "except_groups": ["kb-restricted-readers"], …}
```

What is refused:

- **A group the tenant does not have:** `400 except_group_not_found` ("except_groups names kb-restricted-readers, which no group of the tenant has: create the group first"). A yaml binding naming a group no yaml group of its tenant declares loads with a warning instead, because the group may be in the store. Until it exists the name exempts nobody.
- **A `user` or `token` binding:** `400 acl_binding_invalid` ("except_groups is allowed only on a tenant or group binding"). Retire such a binding instead. A built-in baseline takes no exemption.
- **More than 16 names**, or a name that is not a valid group name.

What it does: every member of `acme` outside `kb-restricted-readers` is denied, tenant operators included, and so is every user created later, by hand or by any gate, until someone adds them to the group. Membership counts through nesting: a member of a group nested in `kb-restricted-readers` is exempt. A group name left dangling later (its group deleted) exempts nobody, so the subtree stays closed.

Do not exempt a floor group (`everyone`, `new-users`, or anything in a gate's `new_user.groups`): every user a gate provisions joins it, so it exempts everyone. A yaml binding that does loads with a warning; a stored one is written and audited as `binding_exempts_floor_group`.

## 4. Lock the list

Adding a member to an exempt group lifts the list for that member, so it asks what retiring the list asks: `retire def:acl/kb-restricted`. A tenant operator's baseline allows that, so until you lock the list, any tenant operator can add members to the group, delete the binding or retire the list.

A lock is a deny on retiring the list. Put it in a **separate list, bound tenant-wide with no exemption**, and let it lock itself too:

```yaml
acls:
  kb-restricted-lock:
    description: Only an admin lifts kb-restricted
    rules:
      - { effect: deny, actions: [retire], resources: ["def:acl/kb-restricted", "def:acl/kb-restricted-lock"] }
acl_bindings:
  - { acl: kb-restricted-lock, tenant_wide: true, tenant: acme }
```

Why separate: a rule in `kb-restricted` itself binds only the subjects that binding applies to, and the group's members are exempt from the whole list, lock included. With the lock inside the exempted list, a tenant operator who is in the group could still add others:

```http
# tenant operator outside the group
POST /v1/_groups/hr-readers/members  {"kind": "user", "id": "bob"}
→ 403 {"code": "acl_denied", "error": "retire def:acl/kb-hr is denied by kb-hr rule 1", …}
# tenant operator inside the group, same lock rule
POST /v1/_groups/hr-readers/members  {"kind": "user", "id": "carol"}
→ 201
```

With the separate lock list, both are refused:

```http
POST /v1/_groups/kb-restricted-readers/members  {"kind": "user", "id": "mallory"}
→ 403 {"code": "acl_denied", "error": "retire def:acl/kb-restricted is denied by kb-restricted-lock rule 0", …}
```

What the lock changes:

| Who or what | Without the lock | With the lock |
|---|---|---|
| A tenant operator adding a member (group routes, the `groupdef` twins) | allowed | `403 acl_denied` |
| A tenant operator deleting the binding or retiring either list | allowed | `403 acl_denied` |
| A tenant operator issuing an invite whose `groups` name the exempt group | allowed | `403 acl_denied` at issue |
| An admin | allowed | allowed: an admin is not held by a lock |
| The gate's manager routes (step 5) | allowed | allowed: the gate's config authorizes them |
| An identity provider's group sync or SCIM joining the user | joined | kept out; the rest of the sync goes on |
| An invite's redemption (an admin's invite, say) | joined | kept out; the redemption completes |

A join kept out is audited as `auth_join_kept_out_locked`:

```json
{"actor_subject": "invite:inv_…", "action": "auth_join_kept_out_locked", "target_tenant": "acme",
 "target_subject": "staff:…", "target_name": "def:acl/kb-restricted",
 "auth_reason": "membership of group kb-restricted-readers not added: an exemption from list kb-restricted names it, and the list is locked against retiring"}
```

An admin then adds the member on the group route, or the website does through step 5.

Whether locked or not, an identity provider's sync never creates a group under a name an exemption lists, and does not join the user to it (audited `auth_exempt_group_not_provisioned`), so a user who can sway the provider cannot claim a name no group holds. A sync never creates a group named like a manager group either.

## 5. Let a website manage membership

A website that signs the tenant's people in through a password gate can keep `kb-restricted-readers` in step with a role of its own. List the group in the gate's `manager_groups`:

```yaml
auth:
  gates:
    staff:
      kind: password
      trusted: true                 # required for access_mode tenant below
      new_user: { access_mode: tenant, groups: [everyone, new-users] }
      manager_groups: [kb-restricted-readers]
```

`access_mode: tenant` is what lets people read the tenant scope with their own tokens, and on a password gate it needs `trusted: true`; without it the load fails (`auth.gates.staff.new_user.access_mode: tenant needs trusted: true`).

The website's credential is an `auth:manage` token, minted by an admin:

```http
POST /v1/_operatortokendef
{"op": "create", "name": "website", "tenant_id": "acme", "subject": "website", "scopes": ["auth:manage"]}
```

The routes, each with `?tenant=acme` (the manager token must name the tenant):

| Route (`/v1/_authgate/staff/…`) | Answer |
|---|---|
| `PUT users/frank/groups/kb-restricted-readers` | `200 {"changed": true, "gate": "staff", "group": "kb-restricted-readers", "member": true, "subject": "frank", "tenant_id": "acme"}`; again, `"changed": false` |
| `GET users/frank/groups` | `200 {"gate": "staff", "groups": ["kb-restricted-readers"], "subject": "frank", "tenant_id": "acme"}`: only the gate's manager groups, never another |
| `DELETE users/frank/groups/kb-restricted-readers` | `200 {"changed": true, …, "member": false}`; again, `"changed": false` |

A tenant operator and an admin may call them too. What they refuse:

| Refusal | When |
|---|---|
| `403 beyond_floor` | The group is not one of this gate's `manager_groups`. |
| `404 group_not_found` | No stored group of that name (a manager never creates one; a yaml-only group is not found). |
| `409 manager_group_not_inert` | The group carries a binding, nests or is nested, or has an `external_id`. |
| `404 user_not_found`, `409 user_erased` | No such user, or an erased one. |
| `403 target_beyond_floor` | For the manager token only: the user is above the gate's floor (another group, a higher access mode, a binding of its own, the tenant's bootstrap owner). |

**A manager group must stay inert.** While a group is listed in any gate's `manager_groups`, the writes that would give it an effect of its own are refused on every transport:

```http
POST /v1/_aclbinding  {"acl": "kb-ro", "subject_kind": "group", "subject_id": "kb-restricted-readers"}
→ 409 {"code": "group_is_manager_group", "error": "… it may not be bound to a list; remove it from manager_groups first"}
POST /v1/_groups/hr-readers/members  {"kind": "group", "id": "kb-restricted-readers"}
→ 409 {"code": "group_is_manager_group", "error": "… it may not be nested in another group; …"}
POST /v1/_groups  {"name": "kb-restricted-readers", "external_id": "idp-123"}
→ 409 {"code": "group_is_manager_group", "error": "… it may not be given an external_id; …"}
```

A yaml config that breaks this fails the load; a stored violation from before the group was listed is logged at boot and refused at every grant. Its only effect is the exemption, which by step 2 lifts no more than the deny an operator made liftable.

**Invites.** A website's invite may name the gate's manager groups beside its floor groups:

```http
POST /v1/_authgate/staff/invites?tenant=acme
{"tenant": "acme", "groups": ["everyone", "new-users", "kb-restricted-readers"], "login": "kim@example.com"}
```

Its redemption joins the user to the group (the lock does not apply: the gate's config authorizes it), after checking again that the group is still listed and inert; if not, the invite is revoked and audited `auth_manage_refused`. Any other group in a website's invite is `403 beyond_floor`. A tenant operator's invite naming the same group is asked the lock question.

**Audit.** Each change through the routes writes `auth_manage_group_added` or `auth_manage_group_removed` with the gate, tenant, subject, the group in `target_name` and the caller with its token suffix, recorded before the change. A no-op writes none.

**Taking it back.** Being in a manager group does not put a user above the floor, so the website can take the group away and reset the user's password. On the gate-less `/v1/_users` routes (disable, delete, change access mode) the floor is the deployment's (`auth.lifecycle.new_user`, `isolated` by default), not the gate's. A user with `access_mode: tenant`, as this gate provisions, is above that floor, and the website's `PATCH`/`DELETE /v1/_users/{subject}` answer `403 target_beyond_floor` whether or not the user holds the group. An operator disables such a user.

`new_user.status: pending` on the gate puts an operator's approval between a website's invite and a working account.

## 6. Check the result

**Explain**, as an operator, about a member of the group:

```http
POST /v1/_authz/explain
{"subject": {"type": "user", "id": "frank"}, "action": {"name": "read"}, "resource": {"type": "document", "id": "tenant:/kb/restricted/plan"}}
→ 200 {"decision": {"decision": true, "outcome": "allow", …},
       "exempted_bindings": [{"binding": {"acl": "kb-restricted", "subject_kind": "tenant", "except_groups": ["kb-restricted-readers"]}, "group": "kb-restricted-readers"}],
       "groups": ["kb-restricted-readers"], …}
```

The same question asked by a member about itself gets the same decision, but no `exempted_bindings`, and the applied bindings without their `except_groups`: those names say who may pass a deny, which a member may not otherwise learn. A member outside the group sees the deny and the list that made it:

```json
{"decision": {"decision": false, "outcome": "deny", "reasons": [{"acl": "kb-restricted", "rule": 0, "effect": "deny"}, …]},
 "applied_bindings": [{"acl": "builtin:member", "subject_kind": "tenant"}, {"acl": "kb-restricted", "subject_kind": "tenant"}], …}
```

To a caller who may read lists, explain also names `dangling_exemptions`: the `except_groups` entries no group of the tenant has (a typo, a deleted group). They exempt nobody.

**Simulate** a draft before writing it. Nothing is stored:

```http
POST /v1/_authz/simulate
{"subject": {"type": "user", "id": "grace"},
 "acls": [{"name": "kb-legal", "rules": [{"effect": "deny", "actions": ["read", "write", "delete"], "resources": ["document:tenant:/kb/legal/**"]}]}],
 "bindings": [{"acl": "kb-legal", "subject_kind": "tenant", "except_groups": ["kb-restricted-readers"]}],
 "requests": [{"action": {"name": "read"}, "resource": {"type": "document", "id": "tenant:/kb/legal/contract"}}]}
→ 200 {"results": [{"changed": true, "now": {"outcome": "allow", …}, "with_draft": {"outcome": "deny", …}}]}
```

For a member of the group the same draft answers `"changed": false`. A draft is held to step 2 (`exemption_on_allow_list`, `list_has_exemptions`). A draft naming a group the tenant does not have is not refused: it shows the decision with that name exempting nobody, where the write would be `400 except_group_not_found`.

**Who is in the group:** `GET /v1/_groups/kb-restricted-readers/effective` (every user, through nested groups) and, for the website, `GET /v1/_authgate/staff/users/{subject}/groups`.

## 7. What the deny covers

For a subject the binding applies to:

| Surface | Result |
|---|---|
| Document ops naming a document under the subtree, by id or by path (`get_document`, `export_md`, `query_chunks` with `document_id`, the chunk ops, history, render and export) | Refused: `Document get_document: the caller's access-control rules do not allow read on document:tenant:/kb/restricted/plan`. |
| Writes under the subtree (`create_document`, chunk writes, `set_path`, Path `mv`, `rm`) | Refused. Path `mv`, `rm` and `set_path` of a hidden name are refused by the `read` deny alone; the rest need `write` and `delete` in the list. |
| Listings: `query_documents`, `search`, `documents_summary`, Path `ls` | Filtered: the documents are absent. |
| Path `resolve` and `stat` of a name in the subtree | Refused. A name that does not exist answers `no such path`, so a guessed exact name is confirmed (never a title or text). |
| Memory search and recall, the Recall tool | Rows of unreadable documents (chunk bodies, facts homed in them, derived units) are withheld before ranking, deduplication and the rerank, so they leave no trace in scores or pages. |
| Prompt memory injection (`{{memory:…}}`, `{{document:…}}`) | The same rows are withheld, on every run path. |
| `query_chunks` with a `document_id` and no `sql` | Asked as a read of that one document, like `get_document`, so the document viewer's chunk tree works for every readable document. |

**What stays refused on the whole scope.** An op that reads the scope without naming a document is refused for anyone a rule denies part of that scope, readable documents included (RFC HT D10): `graph_recall`, `list_facts`, `verbatim_answer`, `verification_stats`, `query_chunks` without a `document_id` or with `sql`, `backlinks`, `related`, `unlinked_mentions`, `get_edges` and `list_types` without a `document_id`, `extract_citations`, `annotation_inputs` and `list_tags` without an id, `node_stats`, and anything with `across_scopes`. In the Web UI that is the document viewer's Connections panel (backlinks, related, unlinked mentions), the fact viewer and coverage bar, and knowledge-base agents that walk the graph.

A member of the group is free of this list's denies, but not of any other partial deny that applies to it: in a tenant with two restricted subtrees, a member of one group still loses these ops through the other's binding.

## Modes

| `LOOMCYCLE_ACL` (or the tenant's `acl_modes:` entry) | The deny |
|---|---|
| `compat` (default) | Enforced. |
| `enforce` | Enforced. |
| `shadow` | **Not enforced.** The read is admitted and logged as `acl_shadow_diverged`. |

Observed under `shadow`, a member outside the group:

```text
POST /v1/_document {"op": "get_document", …}  → 200 {"title": "Plan", …}
WARN authz: acl_shadow_diverged tenant=acme subject=grace action=read resource=document:tenant:/kb/restricted/plan outcome=deny
```

`acl_modes:` may only raise a tenant above the deployment's mode, so a tenant on `compat` or `enforce` cannot be lowered to `shadow` there.

**Running runs.** Under `compat` a run keeps the access-control set taken when it started unless `LOOMCYCLE_ACL_LIVE=1`; under `enforce` it follows the caller's rules as they change unless `LOOMCYCLE_ACL_LIVE=0`. So under `compat`, taking someone out of the group stops their new requests at once, but not a run they already started.

## Limits

- **The manager token grants the role.** Whoever holds it can invite an account of their own into `kb-restricted-readers` and read the subtree. It is bounded by the groups an operator listed and the denies an operator made liftable for them; `new_user.status: pending` adds an operator's approval.
- **An admin is not held by the lock**, and members of the group may do anything in the subtree, moving documents out of it included.
- **Copies are not covered.** The deny governs the document, not text a reader already took from it: an answer, a memory note, a channel message, a run transcript read through the History tool at tenant scope (`history_scope: [tenant]`).
- **A remote memory backend** reranks on its peer under the peer's own credential; the local filter drops denied hits afterwards, but the peer's reranker saw them.
- **Path names leak existence**, as above.
- **Scope-wide ops are lost** for everyone the deny applies to (section 7).
- **`shadow` enforces nothing.**
- **`/v1/_users` judges the deployment floor**, so a website cannot disable or delete a user its gate provisions with `access_mode: tenant` (step 5).
