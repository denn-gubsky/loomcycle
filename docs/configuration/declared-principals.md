# Declared principals — static `(tenant, user)` logins (RFC AO)

[All configuration pages](../CONFIGURATION.md)

Beyond the legacy `LOOMCYCLE_AUTH_TOKEN` (one identity, subject `default`) and runtime-minted `OperatorTokenDef` tokens, you can **declare** stable service identities in the YAML:

```yaml
principals:
  marketing:                                   # informational handle (the map key)
    tenant: acme                               # authoritative tenant — required unless the principal is substrate:admin
    subject: marketing                         # authoritative user id (= scope_id for user-scoped tools)
    scopes: [runs:create, runs:read]           # member access
    token_env: LOOMCYCLE_TOKEN_MARKETING       # env var holding the SECRET (in .env.local)
  ops-admin:
    subject: ops
    scopes: [substrate:admin]                  # admin is EXPLICIT — declared principals aren't admin by default
    token_env: LOOMCYCLE_TOKEN_OPS
```

- **Give `substrate:tenant` only to the tenant's operator.** It is full power inside the tenant ([scope catalog](operator-tokens.md)). The `marketing` principal above has member access, which still reads and changes the tenant's shared data; `substrate:user` is the narrow choice ([what each level can do](../../examples/profiles/server/README.md#what-each-token-level-can-do)).
- **The yaml carries only `token_env` (a name), never the secret.** The bearer value lives in `.env.local` (e.g. `LOOMCYCLE_TOKEN_MARKETING=lct_…`). `token_env` must be `LOOMCYCLE_*`-prefixed (or an allowlisted third-party name) and may **not** name one of loomcycle's own infra secrets (the DSN / pepper / `LOOMCYCLE_AUTH_TOKEN` / upstream MCP token).
- **`tenant` / `subject` / `scopes`** become the resolved `Principal` — authoritative, server-side, never from the wire. `tenant` may be omitted only for a `substrate:admin` principal (whose empty tenant is the all-tenants view); any other principal without one is a config-load error, because list queries read an empty tenant as *every* tenant. `scopes` is validated against the closed [scope catalog](operator-tokens.md); an empty/missing `scopes` authenticates but is gated out of everything.
- **A `subject` may not start with `_`.** That prefix is reserved for the runtime's own names (`_system`, `_admin`, `_operator`); such a principal fails config load.
- **Declaring a principal turns authentication on.** With at least one entry in `principals:`, the server is not in open mode even with no `LOOMCYCLE_AUTH_TOKEN` and no minted admin token: a request without a valid bearer gets `401` (HTTP, gRPC, A2A), `GET /v1/_me` reports the caller's own principal (no `open_mode`), and the server boots on `0.0.0.0`. An **inert** principal counts too: it authenticates nobody, but the declaration says a bearer is required, so a missing env var never opens the server. A config reload that would drop the last principal is refused unless the new config sets `LOOMCYCLE_AUTH_TOKEN`; a minted admin token does not count, because it can be retired right after (from another replica, say) and leave the server open. To move a deployment from principals to minted tokens alone, restart.
- **Who is admin.** Only a principal that lists `substrate:admin` (or the legacy token, or a minted admin token) can mint tokens and use the admin routes. A deployment whose principals are all tenant-scoped has no admin: add an admin principal or set `LOOMCYCLE_AUTH_TOKEN` when you need one. Declaring principals does **not** retire the legacy token (only a minted admin token does). Retiring the last minted admin token stays refused unless the legacy token is set or an admin principal can log in — both judged on the current config, so a reload that adds either one lifts the refusal at once — and a config reload that drops the last admin principal is refused unless the new config sets `LOOMCYCLE_AUTH_TOKEN` — a minted admin token does not count, for the same reason as above; to move admin to minted tokens alone, restart.
- **Resolution order:** minted `OperatorTokenDef` → **declared principal** → legacy token. A token value shared by two declared principals is a config-load error; an empty `token_env` at boot makes that principal **inert** (a startup warning, not an open door).
- **The payoff — alignment by construction.** Use one declared token for **both** the Web UI login (`/ui/login`) and an MCP thin client (`LOOMCYCLE_MCP_UPSTREAM_TOKEN`); both resolve to the same `(tenant, subject)`. Combined with the per-principal `/v1/_mcp` transport (RFC AG), an MCP agent's user-scoped Documents/Memory land under the same user the UI reads — no synthetic-operator mismatch.

**Trigger-spawned runs choose their tenant in the def (RFC N).** An interactive run inherits its tenant from the caller's token, but a scheduler- or webhook-spawned run has no inbound bearer — so the run-execution tenant is declared in the def via `tenant_id:` on a `scheduled_runs:` entry or a `webhooks:` entry. The spawned run then resolves that tenant's agents/skills/MCP and isolates its memory/runs. It is operator-authored def-content (`""` = shared/default). **Security: for webhooks the tenant comes from the static def ONLY — never from the inbound `payload_mapping`** (the attacker-influenceable body must not be able to select another tenant). See `Context.help scheduled-runs` / `Context.help input-webhooks`.

**The webhook def itself is tenant-isolated too (RFC N completion).** Beyond the run-execution `tenant_id` above, every substrate Def's *active pointer* is keyed on `(tenant_id, name)` — a webhook authored by a tenant principal is owned by that tenant and addressed on its own inbound route: `POST /v1/_webhooks/{tenant}/{name}`. The bare-root `POST /v1/_webhooks/{name}` resolves under the shared `""` tenant, so an existing single-tenant deployment (everything `tenant_id=""`) keeps using the unprefixed URL unchanged. A multi-tenant downstream that authors webhooks under a non-empty tenant **must register its delivery URL with the `/{tenant}/` prefix** for inbound deliveries to resolve. (The admin-only triage endpoints — the dry-run `POST /v1/_webhooks/{name}/test`, `GET /v1/_webhooks/{name}/recent-deliveries` and `GET /v1/_webhooks/{name}/delivery-counts` — resolve under `?tenant=` when given, else the bearer's own principal tenant; pass `?tenant=<tenant>` to reach a tenant-owned webhook.)

---
