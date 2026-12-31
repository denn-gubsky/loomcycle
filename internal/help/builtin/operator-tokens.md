---
name: operator-tokens
description: multi-tenant auth — bearer tokens bound to an authoritative principal (tenant + subject + scopes), rotation, audit, and the LOOMCYCLE_AUTH_TOKEN migration.
---
loomcycle's default auth is one shared secret, `LOOMCYCLE_AUTH_TOKEN`:
everyone who holds it can do everything, and the wire `tenant_id` /
`user_id` on a run are caller-asserted LABELS — not trust boundaries.
That is the right shape for one operator and wrong the moment a team or
a small VPS fronts users who don't trust each other's claims.

**OperatorTokenDef** replaces the shared secret with a
substrate of bearer tokens, each bound to an **authoritative principal**
the auth middleware resolves *from the token* and stamps into the
request — so the keys downstream isolation already uses become
authority-derived instead of forgeable.

## The principal model

A token resolves to `{tenant_id, subject, scopes}`:

- **tenant_id** — the data-isolation boundary. Memory tenancy partitions
  on it; distinct subjects under one tenant SHARE the tenant's data
  (they collaborate).
- **subject** — the per-actor id. It becomes the run's `user_id`, so it
  is the **fairness key** and the attribution/audit actor. Fifty
  developers under one tenant get fifty distinct subjects → fifty
  distinct fairness caps, while sharing the tenant's memory.
- **scopes** — a capability set from a closed catalog.

On an authenticated route the principal **overrides** the wire
`tenant_id`/`user_id`; a disagreement is honored server-side and logged
`kind=identity_overridden`. A caller can no longer become a different
user/tenant by editing the request body.

## Scope catalog (closed)

`substrate:admin` (superuser — satisfies every scope), `substrate:tenant`
(tenant operator), `runs:create` (start runs, and write, un-retire, resume
or run now a schedule or inbound webhook, which start them later),
`runs:read`, `channel:publish`, `channel:read`, `runs:delete` (may delete a run tree; tenant-implied, and
not implied for an isolated user or a member token, so grant it by name),
`providers:operator-key` (may spend the operator's
host provider key; tenant-implied), `llm:gateway` (may call the raw model
endpoints; tenant-implied, and needed by name only on an isolated user's
token), `auth:manage` (a website's user-management credential: the password
gate's invite / reset / login management and the user create, list, update
and delete, across tenants, and nothing else — no runs, no data, no token
minting; it must be a token's only scope), `scim:provision` (an identity
provider's SCIM 2.0 credential: the `/scim/v2` service of the deployment's
`kind: scim` gate, in the token's own tenant only, and nothing else; it must
be a token's only scope), `metrics:read` (a Prometheus scraper's credential:
`GET /metrics` and nothing else, no Web UI sign-in; it must be a token's only
scope; an admin mints it, and a tenant operator may mint one for its own
tenant — see "A tenant's scrape token" below), `workers:attach` (a
workspace worker's credential — see "A workspace worker's token" below; it
reaches no API surface at all, and is enforced by the worker endpoint rather
than by a route). Every other catalog scope is enforced by at least one route —
operators can't invent scope names, and the catalog intentionally excludes
scopes no route checks (a scope that enforces nothing is a false
limitation). The default at create is `["substrate:admin"]`, so a first
token keeps "single token, full power". Narrow app tokens
(`["runs:create"]`) are the upgrade path; a route that needs a scope the
token lacks returns **403** with the JSON body
`{"code":"insufficient_scope","error":"insufficient scope","required_scope":"…"}`
and the same scope in `WWW-Authenticate: Bearer scope="…"`.

**`substrate:tenant`** is the middle ground between an admin token and a
narrow `runs:*` app token: it grants FULL power WITHIN the token's own
tenant — runs, channels, authoring all 8 substrate Def families (Agent /
Skill / MCPServer / Schedule / Webhook / MemoryBackend / A2AAgent /
A2AServerCard, where MCPServerDef is the "dynamic MCP tools ingestion"
surface), and registering tool-use hooks — but NOT the operator plane: no
token minting beyond its own tenant's scrape tokens (below), no runtime admin (pause / resume /
snapshot), and no cross-tenant access. It may open a loomcycle-as-MCP-server
session (`/v1/_mcp`) confined to its own tenant, where the admin-only tools
are withheld. It satisfies the within-tenant scopes (`runs:*`,
`channel:*`, the def/hook gate) but never `substrate:admin`. Mint a
self-provisioning tenant (e.g. an app that syncs its own AgentDefs + hooks
at boot) with `--scopes substrate:tenant` instead of handing it admin.
Confinement is automatic — a non-admin principal's def writes are stamped
with its authoritative tenant, cross-tenant reads return an opaque 404, and
a tenant-registered hook fires only on that tenant's runs.

**`providers:operator-key`** gates whether a run may fall back to the
operator's HOST provider API key. It is **tenant-implied** — `substrate:admin`
and `substrate:tenant` (and the legacy `LOOMCYCLE_AUTH_TOKEN`) already have it —
and **inert unless** the deployment sets `LOOMCYCLE_OPERATOR_KEY_RESTRICTION=1`.
To make a tenant pay its own way on a restricting deployment: (1) set the gate;
(2) mint that tenant's principals with granular scopes that OMIT this one (and
`substrate:*`), e.g. `--scopes runs:create,runs:read`; (3) give the tenant its
own provider key (a CredentialDef named after the key env-var). A
restricted run then routes only to providers the tenant can key itself and is
refused **403** `operator_key_restricted` (gRPC `PermissionDenied`) if none —
never touching the operator's key. Because it's tenant-implied, a
`substrate:tenant` token can't itself be restricted; restriction is expressed
with granular tokens (the confined-API-consumer shape anyway).

## Managing tokens

```sh
# Mint a per-developer token (shown ONCE — store it now).
loomcycle operator-token create --tenant acme --subject alice \
  --scopes runs:create,runs:read

# A narrow production token.
loomcycle operator-token create --tenant acme-prod --subject app --scopes runs:create

loomcycle operator-token list                 # all names (no secrets)
loomcycle operator-token list --name alice    # one name's history
loomcycle operator-token rotate --name alice  # new token; old one graces out
loomcycle operator-token retire --name alice  # immediate revoke
```

`create`/`rotate` show the token plaintext exactly once; it is never
persisted or logged (only `SHA-256(pepper ‖ token)` is stored). A lost
token is rotated, not recovered. The same operations are available over
HTTP (`POST /v1/_operatortokendef`), gRPC, the MCP `operatortokendef`
meta-tool, and the TS client's `operatorTokenDef()`.

### From the Web UI (no shell)

When the binary's CLI isn't reachable — a packaged deployment such as the
TrueNAS app — the same lifecycle is in the Web UI: sign in with an admin
(root) token and open **Access → Tokens** in the left menu. Generate (the
secret is revealed once with a copy button), list, rotate, and retire — backed
by the same `POST /v1/_operatortokendef`. The Tokens page is **admin-only** (a
`substrate:tenant` session never sees it); the menu's system group has the
embedded **Presets**, **Runtime** (pause/resume), and **Health**.

## Rotation grace

`rotate` mints a new token for the same principal and marks the prior
one to retire after a grace window (default 24h,
`LOOMCYCLE_OPERATOR_TOKEN_ROTATION_GRACE_SECONDS`, or per-call
`--grace-seconds`). Both authenticate during the window — a zero-downtime
roll. `retire` revokes immediately.

The last admin token cannot be retired unless `LOOMCYCLE_AUTH_TOKEN` or a
`substrate:admin` config principal can take over. Only an admin token with
no scheduled end counts as another one: a rotated token in its grace
window, or one with an expiry, does not. So to replace a leaked token
without waiting out the grace, `rotate` and then `retire --def-id` the OLD
one; to drop the new one too, `create` another admin token first.

## Token lifetime

A token can be minted with a fixed lifetime: `--ttl-seconds N` on
`operator-token create` (`ttl_seconds` on the `create` op), or
`{"ttl_seconds": N}` in the body of `POST /v1/_users/{subject}/tokens`.
It stops authenticating when the lifetime runs out, exactly as a retired
token does. Use it for a token that lives on a machine you do not
control.

- `rotate` does not extend a lifetime: the replacement expires when the
  original would have. An expired token cannot be rotated.
- A token holding `substrate:admin` cannot have a lifetime — it would lock
  the deployment out when it ran out.
- The per-user mint also takes `name` (a label, stored as `u-<name>`) and
  `max_active` (keep at most N of the user's tokens alive; the oldest
  beyond it are retired). An unknown field in that body is refused.
- A token cannot mint one that outlives it: when the minting token has a
  lifetime, a longer `ttl_seconds` is refused and a mint that asks for
  none ends when the minting token does.
- Nor one less restricted than itself: a minted token (a per-user token,
  or an operator token from `create`) carries the stricter of each
  restriction of the minting token and of the request — `retention: none`
  if either has it, the lower `rate`, only the `overrides` both allow, only
  the `agents` both list. A `rotate` of a token less restricted than the
  rotating token in any field is refused, since the caller would get its
  secret; it never narrows the token.
- `LOOMCYCLE_USER_TOKEN_MAX_TTL_SECONDS` caps a per-user token's
  lifetime; with it set, a mint that asks for none gets the cap.
- An expired token's row is deleted 7 days after it expired. A token
  minted without a lifetime is never deleted this way.

## Token authority: frozen or inherit

A per-user token is `frozen` (its scopes are the grant of the user's
`access_mode` at mint) or `inherit` (its scopes are the grant of the
user's CURRENT `access_mode`, re-read on every request, so promoting or
demoting the user needs no new token). Tokens are minted frozen unless
the operator sets `LOOMCYCLE_TOKEN_AUTHORITY_INHERIT=1`, which makes
per-user and gate-issued tokens inherit. The per-user mint body may ask
for either with `"authority": "inherit"` or `"frozen"`. Operator tokens
are always frozen.

- An inherit token is refused once its user is disabled, pending or
  deleted. Its restrictions still apply after a promotion.
- `rotate` keeps the mode. The mint answer and listings show
  `"authority": "inherit"`; `Context op=self` reports `authority`.

## Limiting a token to certain agents

`--agents a,b` on `operator-token create` (`agents` on the `create` op,
or `{"agents": [...]}` in the body of `POST /v1/_users/{subject}/tokens`,
or `agents:` on a declared principal) limits the token to starting those
agents as top-level runs.

- Any other agent is refused (`agent_not_allowed`), whether or not it
  exists.
- The token is limited to the run endpoints: starting, continuing,
  reading and controlling runs. It is refused everywhere else
  (`restricted_token`) whatever its scopes — definitions, team walks,
  schedules, the model gateways, a direct decision, channels, memory,
  documents, the credential store, A2A. It may still ask which per-run
  settings a run of a listed agent may set
  (`GET /v1/_agentdef/{name}/overridable`).
- A sub-agent that a listed agent spawns is not limited; it follows the
  parent agent's definition.
- The list is fixed at mint and carried over by `rotate`. An empty list
  is refused. A token holding `substrate:admin` cannot have one.

## Locking a token's per-run settings

`--overrides none` on `operator-token create` (`overrides` on the
`create` op, `{"overrides": "none"}` in the body of
`POST /v1/_users/{subject}/tokens`, or `overrides: none` on a declared
principal) locks the per-run overrides for runs the token starts: the
model, provider, tier and effort, the `routing` block, the limits, sampling, compaction,
output format, hooks and the rest. A list (`--overrides effort,tier`)
names the ones the token may still set.

- A request that sets a locked setting is refused
  (`override_not_allowed`, naming the field); it is never ignored.
- It applies at a run start, a continuation, a configured run and a
  retune.
- Fields that only narrow, bound or name a run (`tools`,
  `allowed_hosts`, `max_wall_seconds`, `idempotency_key`, `metadata`)
  are not locked.
- The lock is fixed at mint and carried over by `rotate`.
- To lock an agent for every caller instead, an operator included, set
  `allow_overrides: false` on the agent's definition.
- To learn which settings a run of an agent may set before sending it,
  `GET /v1/_agentdef/{name}/overridable` answers for the calling token:
  one entry per setting, `overridable` true or false, and the lock that
  refuses it (`token_locked`, or `agent_locked` for the agent's own
  `allow_overrides: false`).

## Limiting how often a token starts runs

`--rate-per-minute N [--rate-burst M]` on `operator-token create` (`rate`
on the `create` op, `{"rate": {"per_minute": N, "burst": M}}` in the body
of `POST /v1/_users/{subject}/tokens`, or `rate:` on a declared principal)
bounds how often the token may start runs. `burst` is how many it may
start at once from idle (default: `per_minute`).

- A start past the rate is refused (`rate_limited`) with the time to
  wait. Nothing is read or written for it.
- A run start, each child of a batch, a continuation, a replay, a
  configured run and a direct decision each count as one. Sub-agents and
  an agent's own calls do not.
- The rate is per user: two tokens of one user share it.
- `LOOMCYCLE_RUN_RATE_PER_MINUTE` (with `LOOMCYCLE_RUN_RATE_BURST`) sets
  a default for tokens that carry no rate. It does not bind an admin, a
  tenant operator or the legacy token.
- It is per replica.

## Making a token's runs no-trace

`--retention none` on `operator-token create` (`retention` on the `create`
op, `{"retention": "none"}` in the body of
`POST /v1/_users/{subject}/tokens`, or `retention: none` on a declared
principal) makes every run the token starts a no-trace run: what the run
says is delivered to the caller and stored nowhere.

- A request or an agent cannot loosen it: asking for `default` still runs
  as `none`.
- Such a token cannot store a prompt as a draft, start a team walk, or
  continue a chat (`retention_none_unsupported`).
- The setting is fixed at mint and carried over by `rotate`.
- See `loomcycle help no-trace-runs` for what a no-trace run keeps and
  what it cannot do.

## A workspace worker's token

A worker that runs agents' workspaces attaches to the core with a
token holding `workers:attach` and nothing else. The token sits on a machine
that runs model-chosen commands, so it is good for nothing but attaching: every
HTTP route, gRPC RPC and MCP tool refuses it, it does not sign in to the Web
UI, and its access-control baseline (`builtin:worker-attacher`) denies every
question.

- **Tenant-bound** (the default): the worker serves the runs of the token's
  `tenant_id` only. `create` with `scopes: ["workers:attach"]` and that tenant.
- **Shared**: an admin adds `"worker_shared": true` (`--worker-shared` on
  `operator-token create`, or the "shared worker" box on the Web UI's Tokens
  page), and the worker serves every tenant. Refused on any other scope set,
  and from a tenant operator.
- An admin token and the legacy `LOOMCYCLE_AUTH_TOKEN` are refused at attach:
  on a worker either would be the whole deployment. So is a person's sign-in
  token.
- A rotation keeps `worker_shared`.

## A tenant's scrape token

A `metrics:read` token holding `tenant_metrics` reads only its own tenant's
series on `GET /metrics`: the runs, tokens, cost, provider and tool-call
series labelled with its tenant, and none of the runtime-wide ones (process,
concurrency, lanes, pools, build info) or another tenant's. Without it a
`metrics:read` token sees everything, whatever its tenant.

- A tenant operator (`substrate:tenant`) may mint such a token for its own
  tenant, and no other token: `create` with `scopes: ["metrics:read"]`;
  `tenant_id` is its own (omit it), and `tenant_metrics` is always on (an
  explicit `false` is refused). Every other scope set or field is refused.
- The stored name is `u-metrics-<name>`. The subject defaults to
  `metrics-<name>`; one given must start with `metrics-` and must not be a
  user of the tenant. A tenant holds at most 32 live scrape tokens. The
  lifetime is held to the minting token's own.
- The same operator may `list`, `get`, `rotate` and `retire` its tenant's
  scrape tokens; any other token answers as one that does not exist. A
  rotation keeps the tenant and the restriction, ends no later than the
  rotating token, and takes a `grace_seconds` no longer than the default.
- An admin may set it with `"tenant_metrics": true` (`--tenant-metrics` on
  `operator-token create`); it is refused on any token whose scopes are not
  exactly `["metrics:read"]`.
- Under access control each op asks `mint`, `manage` or `read` of
  `principal:token:metrics` (an admin's ops ask it of `principal:token:*`);
  the tenant-operator baseline allows them. The route itself asks only
  `read principal:token:*`, so a `mint` deny leaves `get` and `list` open.
- A retired token cannot be rotated, on any path.

## Open mode, and what turns authentication on

With no `LOOMCYCLE_AUTH_TOKEN`, no `principals:` in the config and no
admin-scoped OperatorTokenDef, the server runs in **open mode**: every
route is served with no bearer, and it refuses to start on an address
beyond loopback unless `LOOMCYCLE_ALLOW_OPEN_MODE=1`. HTTP and gRPC both
refuse an open-mode request for a host name that is not loopback, the
listener's own address or the `LOOMCYCLE_PUBLIC_URL` host
(`open_mode_cross_site`), with that opt-in set too: a client that calls by a
container's service name or a LAN address needs a token. Any one of the
three turns authentication on. A declared principal counts even when its
`token_env` is empty at boot: it authenticates nobody, but the server
still requires a bearer. Only a principal with `substrate:admin` can mint
tokens; if none of the declared principals has it, add one or set
`LOOMCYCLE_AUTH_TOKEN` when you need an admin.

A running server never goes back to open mode. If its last admin token
ends (retired on another replica, or expired), a request with no live
credential gets `401`; live non-admin tokens and their sessions keep
working, but nobody can administer the server. The log says so at error
level. To get back in, set `LOOMCYCLE_AUTH_TOKEN` or declare a
`substrate:admin` principal, then restart.

A deployment that has had an admin token does not start in open mode. The
store remembers the first one, also after its row is swept. A server or
replica that starts with no live admin token, no `LOOMCYCLE_AUTH_TOKEN` and
no config principal then refuses to start, on loopback too. To go back to
open mode on purpose, set `LOOMCYCLE_ALLOW_OPEN_MODE=1`: the server starts
open and logs an error at every start. Do not leave it set: it also lifts
the refusal beyond loopback, so a later bind to `0.0.0.0` would serve admin
to the network. On a laptop where you once tried tokens, set
`LOOMCYCLE_AUTH_TOKEN` instead. After an upgrade, a deployment whose admin tokens all
expired and were swept before it is not remembered.

## Migration from LOOMCYCLE_AUTH_TOKEN (zero-disruption)

The legacy shared secret keeps working until the **first admin-scoped**
OperatorTokenDef exists; then it's disabled (a startup/triage log names
it). To upgrade WITHOUT a flag day, bind the existing env token as a real
admin principal so it keeps authenticating:

```sh
loomcycle operator-token create --tenant default --subject ops --copy-from-env
```

`--copy-from-env` imports `$LOOMCYCLE_AUTH_TOKEN`'s hash (it is never
re-displayed). Now distribute per-principal tokens at your own pace.

## Configuration

- The token pepper, mixed into the token hash so a database writer cannot
  insert a row for a token of their choosing, is derived from
  `LOOMCYCLE_SECRET_KEY`; with no key, tokens are hashed with no pepper and
  the server warns at boot.
- `LOOMCYCLE_OPERATOR_TOKEN_PEPPER` is legacy; don't set it on a new
  deployment. Beside `LOOMCYCLE_SECRET_KEY`, it only lets the tokens it
  hashed log in, and each moves onto the derived pepper at its next login;
  the boot log counts the rows left under it, and the variable can go at 0
  (re-mint a token not used by then). Alone, it hashes as before, with a
  boot warning. Never logged.
- Tokens minted before a pepper existed carry an unpeppered hash. Under a
  derived pepper they are refused at login, and the boot log names them by
  def_id, until the operator moves them onto the pepper with
  `loomcycle tokens rewrap`, run with the server's config and environment.
  Without flags it prints the pepper fingerprint (it must match the
  server's boot log) and lists the live rows (def_id, name, tenant,
  subject, scopes, times, a per-row fingerprint) and a digest of the set;
  it then rewraps only the rows named `--def-id <def_id>@<fingerprint>`,
  or the listed set with `--all-listed <digest>` (refused if a named row
  was added, retired or changed since). Retired or expired rows are never
  rewrapped. Fields print quoted; a row no mint writes (an odd def_id,
  control or non-printable characters) is flagged suspicious and never
  rewrapped. It refuses when the table looks read with the wrong
  `LOOMCYCLE_SECRET_KEY`. A row you never minted was written into the
  database: retire it instead. Safe while servers run; a rewrapped token
  logs in without a restart and moves to the current form at its next
  login. A token under the pepper `LOOMCYCLE_SECRET_KEY_PREVIOUS`
  derives keeps logging in (and is rehashed) while that key is set. Tokens
  are not all that needs that key: `loomcycle secrets status` counts what is
  left in every store, and `loomcycle secrets reseal` moves the sealed
  values (see topic `credentials`). Upgrade
  every replica together: an older release cannot read a rewrapped or
  rehashed token, and rolling back means re-minting tokens.
- `LOOMCYCLE_AUTH_CACHE_TTL_SECONDS` — per-replica resolution cache TTL
  (default 30; `0` disables it for immediate revocation). A token
  mutation flushes the cache locally and, in a cluster, broadcasts a
  flush over the backplane (`loomcycle.operator_token_changed`), so
  typical revocation propagates in one round-trip; the TTL is the
  worst-case backstop.
- `LOOMCYCLE_AUDIT_LOG_PATH` — JSONL audit of every create/rotate/retire
  (`{ts, actor_*, action, target_*, scopes_*}` — never a token or hash).
  Per-replica local file; ship it with logrotate/fluentd/Loki. With a
  sign-in gate, `auth.mode: strict` or a `LOOMCYCLE_ACL` other than
  `compat` (or `LOOMCYCLE_AUDIT_STORE=1`) the same records also go to the store-backed,
  hash-chained audit trail: `loomcycle audit verify` checks it and
  `GET /v1/_audit` exports it.
- `LOOMCYCLE_LOG_LEVEL=debug` — also logs a server-side line for each
  rejected bearer (the wire 401 stays opaque regardless).

## Beyond tokens

The same substrate carries sign-in gates (OIDC, OAuth, password, passkeys,
external, header, AWS IAM), SCIM provisioning, access-control lists with
groups and bindings, and the hash-chained audit trail. Not included:
SAML, automated rotation policies, and compliance evidence.
