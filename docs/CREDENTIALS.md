# Tenant credentials (CredentialDef) — RFC AR

CredentialDef is a **secure, per-tenant, encrypted-at-rest** store for named API
secrets — provider keys, search-provider keys, **per-user Telegram/Slack bot
tokens** — that other config references by name and the runtime binds
server-side. The model never sees a secret value.

> Why not just env vars? loomcycle's `${LOOMCYCLE_*}` refs resolve from **host**
> env, which a tenant can't set. CredentialDef gives per-tenant (and per-user)
> secrets a durable, encrypted, isolated home a tenant manages themselves.

## Enabling it (operator)

The inline backend encrypts secrets with a deployment master key. Generate one
and put it in `.env.local` (it's a secret):

```
LOOMCYCLE_SECRET_KEY=$(openssl rand -base64 32)   # 32 bytes, base64
```

- **Fail-closed:** with no `LOOMCYCLE_SECRET_KEY`, inline credentials can't be
  created (the runtime never stores plaintext). External backends aren't affected.
- **Rotation:** set `LOOMCYCLE_SECRET_KEY_PREVIOUS` to the old key. Rows sealed
  under it still open while new writes use the new key. Then follow
  [Changing the secret key](#changing-the-secret-key).
- **It also keys operator tokens.** The token-hash pepper is derived from this
  key (the legacy `LOOMCYCLE_OPERATOR_TOKEN_PEPPER` only lets its own tokens
  log in until they move), so removing it logs out every
  operator token, and `LOOMCYCLE_SECRET_KEY_PREVIOUS` must stay until every
  token has logged in once under the new key (each is rehashed at that login),
  and until everything else under the old key has moved too (below).
  Tokens minted with no pepper (before v1.119.0, or before the key was set)
  are refused until you review them and rewrap the ones you minted with
  `loomcycle tokens rewrap`. See CONFIGURATION.md, "Token pepper".
- **A stored credential that can't be decrypted is never replaced.** If the key
  is removed, rotated without `LOOMCYCLE_SECRET_KEY_PREVIOUS`, or wrong — or a
  row is corrupt — every credential stored under it is *held but unusable*,
  exactly like an expired one: a provider call that names it fails instead of
  using the operator's provider key, an MCP / hook header or a
  webhook verification secret refuses the call or delivery. The error names
  the credential, never key material. Only a name with **no stored row** falls
  back as before. (A store *read* error still falls back, logged: it says
  nothing about whether the run holds a key, and failing closed on it would
  turn a database blip into an outage for every tenant.)
- **Queued runs:** the same key seals a queued run's `user_bearer` and
  `user_credentials` on its row while it waits for a slot, so a restart can
  queue it again. Without the key such a run still queues, but a restart fails
  it (its secrets were never stored).

Encryption: AES-256-GCM, a per-tenant key derived via HKDF from the master key,
with the ciphertext bound to its row (a row copied to another tenant/name won't
decrypt). Credentials are **excluded from snapshots** (secrets don't ride out on
backups; a restore re-provisions). The one exception is an OAuth credential's
settings, never its secrets — see [Connecting through OAuth](#connecting-through-oauth--oauthname).

### Changing the secret key

`LOOMCYCLE_SECRET_KEY` protects more than credentials. After you change it, some
values still need the old key, which you keep in `LOOMCYCLE_SECRET_KEY_PREVIOUS`.
Two commands help. Both run with the server's own config and environment, on the
server's host or in its container:

- `loomcycle secrets status` counts, per store, what is under each key, and says
  what still needs the previous one. It opens no secret and changes no data.
- `loomcycle secrets reseal` seals stored secrets again under the new key.

They print key ids, never a key. A key id is 16 hex characters made from the
key's SHA-256. The server logs both ids at boot while a previous key is set, and the
status route shows them. So the key must be random: make it with
`openssl rand -base64 32`. Someone who sees the id of a key made from a word or a
phrase can guess the key and check the guess.

| What depends on the key | How it moves to the new key |
| --- | --- |
| Credentials, OAuth connections, Crypto tool keys and KMS references; authenticator (TOTP) secrets; OpenID Connect signing keys; the secrets of queued runs | `loomcycle secrets reseal` |
| Operator tokens | At the token's next use. A token nobody uses must be minted again |
| Passwords | At the person's next sign-in, or by a reset |
| Recovery codes | They do not move. The person makes a new set |
| Audit chain signatures | **They do not move in this release** (see below) |

**If the old key leaked, do not wait.** The rest of this section keeps the old key
until nothing needs it. After a leak that is wrong: while it is configured, someone
who has it and can write the database can insert a working admin token. Instead:

1. If the store-backed audit trail is on, take an audit export of each chain, as an
   admin: `GET /v1/_audit?tenant=<tenant>`, and without `tenant` for the operator chain.
2. Do steps 2 to 4 below: set the new key, stop and start all replicas, run `reseal`.
3. Remove `LOOMCYCLE_SECRET_KEY_PREVIOUS` at once and restart, even if `status` still
   says that it is needed. Keep the old key offline.
4. Mint new tokens for clients that used an old one, and reset the passwords and
   recovery codes of people who have not signed in since.

The price is the audit chain. New audit rows are written as before, but
`loomcycle audit verify` reports a break and the retention prune refuses until a later
release can hand the chain over to the new key. The export and the offline key are
what proves the older rows until then.

`reseal` does not undo a leak. Whoever had the old key and a copy of the database can
still read that copy. Change the secrets themselves too: credentials, provider keys,
Crypto tool keys.

**The steps:**

1. Take a database backup. If the store-backed audit trail is on, run
   `loomcycle audit verify --all` and keep an export.
2. Set the new key as `LOOMCYCLE_SECRET_KEY` and the old one as
   `LOOMCYCLE_SECRET_KEY_PREVIOUS`, on every replica.
3. **Stop all replicas, then start them.** Do not restart them one by one: the
   audit chain then fails `audit verify` and the retention prune stops, and this
   release cannot repair it. Everyone signs in to the Web UI again.
4. Check that every replica logs the same two key ids. Run
   `loomcycle secrets reseal`: a dry run that writes nothing. Then run it again with
   `--server-key <key id>`, where the id is `current_key` in the **server's** boot
   log. Copy it from there and not from the dry run: it proves that you are not
   sealing values under a key the server does not have.
5. Run `loomcycle secrets status`. Remove the previous key and restart only when it
   says "The previous key is no longer needed by this database."
   `--list` names the tokens and people that are left, so you can ask them to sign
   in. `--check` exits 1 while the previous key is needed, for a script.

A backup from before the change still needs the old key. Keep that key offline for
as long as you keep the backup.

**What `reseal` does.** It is safe while servers run, once every replica has both
keys, and safe to stop and run again. Each row is one write, made only if the row
has not changed since it was read. A row that changed, or an OAuth credential that
is being refreshed or connected, is counted as in use: run the command again. A
row that does not open is counted and left as it is. `updated_at` does not change.
It exits 1 when rows are left under the previous key, and 2 when it refuses. If
`reseal` writes an OAuth credential in the moment between a sign-in's return and its
first write, that sign-in is refused before its code is used, and the person starts it
again.

**Crypto keys** hold one sealed value per version. `reseal` moves each version that
opens and leaves the others as they are. It names the key and the version that does
not open, and says which of these it is:

- *Retired* (below `min_version`): nothing uses it any more, so it does not keep the
  old key needed. Often it was sealed under a key from an earlier change. `status`
  lists such versions apart from the counts. Remove one with `CredentialDef`
  `op=delete_version`. Until then the Crypto key cannot be exported.
- *In use*: the Crypto key does not work now. If the version names the previous key,
  that key still counts as needed. **Do not delete the Crypto key:** its other versions
  may be all that can decrypt older data. Restore it from a backup, or give the version
  up: `op=set_min_version`, one above it, retires it and every version below it for good.

**What this release does not do.** It does not move the audit chain. The audit
trail is on by itself when there is more than one principal, so on such a
deployment the previous key must stay, or `loomcycle audit verify` reports a break and
the retention prune refuses. `status` tells you if old signatures are left. With
`LOOMCYCLE_AUDIT_RETENTION_DAYS` set they age out, but a quiet chain can keep one.
For the same reason do not change the key a second time while `status` still says
that the audit chain needs the previous one.

**Going back to an older release** after new recovery codes were made: that release
does not accept them. People make a new set. Everything else is read as before.

**Over HTTP.** `GET /v1/_secrets/status` gives the same counts to an operator with no
shell. It needs `substrate:admin`; a tenant operator gets 403, because the counts
cover the whole deployment. It returns no name, hash or secret, and does not mention
retired versions of Crypto keys:

```json
{"replica_id":"r1","current_key":"<key id>","previous_key":"<key id>",
 "stores":[{"store":"credentials","counts":[{"key":"previous","key_id":"<key id>","rows":2}]},
           {"store":"audit_chain","partial":true,"counts":[{"key":"previous","rows":3}]}],
 "needs":["reseal","audit"]}
```

`key` is `current`, `previous`, `other` (neither key opens it) or `not_recorded`
(recovery codes stored by an older release). `needs` lists what still holds the
previous key: `reseal` (run the command), `audit` (keep the key), `people` (tokens,
passwords, recovery codes). The audit check is partial: it reads three signatures per
chain, not every row. So an empty `needs` means that this check found nothing, not
that the key can go; only `loomcycle secrets status` answers that. The key ids are
those of the replica that answers, so ask each replica at its own address to compare
them. If the count fails or takes more than 30 seconds the answer is 503.

A replica counts at most once in 30 seconds. Requests in between get the last answer,
and the `Age` header says how many seconds old it is. So wait 30 seconds after a
`reseal` before you read the route. A count reads all credentials, authenticator
secrets, signing keys and live tokens, and looks through `runs`, `user_credentials` and
`user_recovery_codes`. `runs` has no index for this, so on a deployment with millions of
runs the count is slow and can reach the 30 seconds. Use `loomcycle secrets status`
there, which has no time limit, and do not poll the route from a monitor.

There is no gRPC, MCP or client-library twin, and no route that reseals.

## Managing credentials (tenant)

Via the `credentialdef` MCP meta-tool (thin client) or in-band
(`tools:[CredentialDef]`). Ops: `create`, `get`, `list`, `delete`.
`get`/`list` return **metadata only** — never a secret.

```jsonc
// tenant-shared secret (all agents in the tenant)
{"op":"create","scope":"tenant","name":"serper_api_key","value":"<secret>"}

// per-user secret — keyed to YOUR subject; another user can't read it
{"op":"create","scope":"user","name":"telegram_bot_token","value":"<secret>"}
```

Scope is `tenant` | `user` | `agent`; `scope_id` is derived from your identity,
never supplied — except by an operator placing a credential for someone else
([below](#placing-a-credential-for-a-user-or-an-agent-operator)). `create` is create-or-rotate (re-supplying the value re-seals it).

A `tenant` credential is changed only by an operator (an admin, or a
`substrate:tenant` token), or by a run an operator started. A member may use one
and read its metadata; its `create`, `delete`, `rotate` and the other writes at
tenant scope are refused, a new name included, in every `LOOMCYCLE_ACL` mode. The
scope defaults to `tenant`, so a member passes `"scope":"user"` for its own. To
let a member manage one tenant credential, bind it a rule that allows `manage` on
`credential:tenant:<name>`. The rule does not reach a tenant **OAuth** credential:
creating, connecting, disconnecting and deleting one always take `substrate:tenant`
or an admin.

An `agent` credential is used by everyone's runs of the agent, before their own
and the tenant's. A run changes one only when an operator started it, or the
member who holds the agent did (who made its active version the active one,
outside a run; a yaml, bundled or shared agent is an operator's). Any other member's run is
refused, in every `LOOMCYCLE_ACL` mode: pass `"scope":"user"` to store the value
as the user's own, or have an operator place it for the agent. A rule that allows
`manage` on `credential:agent:<name>` lets a member's runs write that credential
name for any agent.

What a holder's run stored is used only while that member holds the agent. After
that every use is refused, with nothing in its place, and `get` and `list` show
`former_holder: true`. An operator deletes it from outside a run (`delete` with
the agent's `scope_id`; the operator's `list` shows it), and the next scope's
credential is used again; or the new holder or an operator stores it again in a
run. Placing one over it works too, but not for a provider key, since a placed
credential always has `allowed_urls`. What the rule does not cover, and what to
check on upgrade: [credentials](security/credentials.md).

The same goes for a `lend_to` a holder's run set, on a value an operator stored
too: when that member no longer holds the agent, a child's use through the lend is
refused, and `get` and `list` show `lend_former_holder: true`. The value itself
stays in use for the agent. The new holder or an operator sets `lend_to` again in
a run (`set_lend_to`).

A run that records nobody who started it is refused both too once sign-in is
configured; [which runs those are, and what to do](security/credentials.md).

### What the audit trail records

Every change made through `CredentialDef` is recorded, never the value, a hash of it, or `allowed_urls`:

| change | action | `credential_reason` |
|---|---|---|
| a secret is stored or rotated | `credential_set` | `created` or `replaced` |
| a secret is deleted | `credential_deleted` | `deleted`, or `deleted_former_holder` when an operator clears one from outside a run |
| an operator places or removes one, or its owner takes it over | `credential_placed`, `credential_place_deleted` | [below](#placing-a-credential-for-a-user-or-an-agent-operator) |
| `lend_to` is changed | `credential_lend_set` | `lend_to_changed` |
| a crypto key is made, changed or deleted | `crypto_key_*` | |
| an OAuth credential is made or deleted | `oauth_create`, `oauth_delete` | |

A `credential_*` record names the caller (whoever started the run, in a run; empty when the run records nobody), the tenant,
`credential_scope`, the credential's name, the user of a user-scope one, and in
a run `credential_run_id` and `credential_agent` (for an agent-scope credential,
always the agent it belongs to).

`actor_class`, on all of these, says what the caller was: `member`, `operator` (of
the tenant) or `admin` outside a run, `run` for a change made in a run (the actor
is whoever started it), `nobody` in an open-mode install.

The record is written **before** the change, with `change_status: "intent"`. If
the audit store cannot take it, the change is refused (`audit_unavailable`, HTTP
503; send it again later) and nothing is stored, deleted, connected or revoked. One
exception: when an OAuth credential is replaced by another while it is being deleted,
its grant may already be revoked at its server by the time the store fails; the refusal
then says so, and the credential now stored is left alone. This
holds for every row above and for the OAuth connect and disconnect. When the change
then fails, a second record follows with `change_status: "failed"`; or `"partial"`,
with `change_counts` `{"grants_revoked": 1}`, when an OAuth credential's grant was
revoked at its server and the credential here could then not be cleared or deleted
(try it again), or had been replaced by another before it was deleted. The delete
then goes on with the new one under an intent of its own. So an intent with neither after it is a change that was made, or
one a crash or a failing audit store left alone
([more](configuration/audit-trail.md)). A `set_min_version` to the value the key
already has changes nothing and leaves no record. A key's or an OAuth credential's intent has no `crypto_outcome` or
`oauth_outcome`; one refused before anything was tried is a single record with
the outcome `refused`. `crypto_key_export` changes nothing, but it follows the
same rule: a key that cannot be recorded as exported is not handed out.

While the audit store is down a leaked credential cannot be deleted here either:
revoke it where it was issued.

### Expiry — `expires_at`

`create` takes an optional RFC3339 `expires_at`. It is **enforced**: from that
instant on (`now >= expires_at`) the credential is refused everywhere it is
referenced — a `$cred:` header (the MCP call is refused; a closed hook denies), a
remote peer's or git source's key (the dial or clone is refused), a `$ghapp:` App
config (no token is minted, a cached one is not served), a webhook's stored
verification secret (the delivery is refused; an expired `previous_secret` just
drops out of a rotation), and a provider / tool key override. The error names the credential,
its scope and when it expired, never the value.

**An expired credential is never replaced by the operator's value.** Where a
*missing* credential falls back to something the operator supplies, an expired
one does not:

- **Provider / tool key override** (below): the LLM call fails with the expiry
  error instead of using the operator's host key, and the provider cascade does
  not carry it to another provider on the operator's key either. `WebSearch`
  fails the search the same way. A run restricted from operator keys
  (`LOOMCYCLE_OPERATOR_KEY_RESTRICTION`) does not count a provider whose key
  expired as one it can key — the same answer a URL-restricted key gets — so it
  is routed to a provider it holds a valid key for, or refused
  `operator_key_restricted`.

Also:

- An expired credential does **not** fall through to a less specific scope: a
  user whose own token expired is refused, not sent under the tenant's token of
  the same name.
- The row is **kept**: `get` / `list` show it with `"expired": true` (and
  `"expired": false` while it is still valid).
- To rotate, `create` it again with the same name. A create without `expires_at`
  clears the expiry; send a new one to keep it time-bound.
- `create` refuses an `expires_at` that is not in the future (such a credential
  could never be used) or is past the year 2262; leave it unset for no expiry.

### Restricting where a credential may be sent — `allowed_urls`

`create` takes an optional `allowed_urls`: the https URLs the value may be sent to, and http URLs on the operator's private hosts (below).

```jsonc
{"op":"create","name":"repo-acme-app","value":"<token>",
 "allowed_urls":["https://github.com/acme/app"]}
```

It answers a question a secret store otherwise cannot. When the destination of a request comes from somewhere untrusted, such as a repository URL in a webhook body, is this the place the secret was stored for?

| `allowed_urls` | Meaning |
|---|---|
| left out | no restriction. A hook's header does not send such a credential (below) |
| `[]` | the value is sent nowhere. It can still be compared against, which is what a webhook signing secret needs |
| a list | the value is sent only to a URL under one entry |

- **Matching.** By host, exactly and without regard to case, and by whole path segments. `https://github.com/acme/app` covers `https://github.com/acme/app.git` and what is under it, and does not cover `https://github.com/acme/app-fork` or `https://github.com/acme`.
- **Entries** must be plain https URLs: no user or password, no query, no fragment, no encoded or dotted path segment. At most 32. `get` and `list` show them in canonical form.
- **http, on the operator's private hosts only** (RFC IG). An entry may be `http://host[:port]/path` when its host is on `LOOMCYCLE_HTTP_PRIVATE_HOST_ALLOWLIST`: a host name only when an entry names it **exactly** (case aside; a suffix entry such as `internal` does not qualify `git.internal`), an IP address when it is inside a listed CIDR range. Under `LOOMCYCLE_HTTP_PRIVATE_HOST_ALLOWLIST_MODE=cidr_only` only an IP address qualifies. Any other http entry is refused at `create` (and at a placement), naming the host: `allowed_urls[0]: http is allowed only to a host on LOOMCYCLE_HTTP_PRIVATE_HOST_ALLOWLIST, named exactly or inside a listed range; "forge-mcp" is not on it`. The canonical form drops `:80` as it drops `:443` for https, and an http entry never covers the https URL or the reverse. Every send checks the list as it is then, so taking a host off it stops delivery at once. A send over http must also connect to a private, loopback or link-local address, judged on the connection itself: a listed name whose DNS answers a public address is refused before anything is written, and the request never goes through a proxy (`HTTP_PROXY` included). Today only MCP server connections send a credential over http; the other senders (hooks, remote memory and document peers, git, outbound webhooks, egress routes, tenant telemetry) refuse it. An OAuth credential's explicit `allowed_urls` (and a snapshot restore of one) follow the same placement rule. The value then travels unencrypted on that network segment; listing the host is the operator accepting that.
- **A restricted credential is given only to a caller that names its destination,** and only when the destination is covered. These name one:
  - an MCP server's `$cred:<name>` or `$ghapp:<name>` header: the server's URL;
  - a hook's webhook header: the hook's callback URL;
  - a remote memory backend's or document source's `api_key_env: "$cred:<name>"`: its `base_url` (saving such a definition checks this too);
  - a git source for an ephemeral volume: the repository's URL.

  A provider key names no destination, and a restricted credential does **not** resolve there — and, like an expired one, nothing is used in its place: the provider call fails naming it instead of taking the operator's key.
- **A hook's header credential needs `allowed_urls`.** A webhook hook sends a `$cred:`, `$ghapp:` or `$oauth:` header only when the credential's `allowed_urls` cover the hook's URL. This is one rule for every author, an admin and the server's yaml included, and for every place a hook is attached. Saving a HookDef, agent, team or channel whose hook breaks it is refused. Each call checks again, so a credential changed later, and a hook stored earlier, are held to it too: the hook is then **not called**, and its `fail_mode` decides (`open`, the default, goes on without the hook; `closed` stops the call). The server logs one warning per hook and credential, `hooks: hook not called: its header credential has no allowed_urls`, with the hook, its tenant and the credential's name. A hook's `signing_secret` is not sent, so it needs no list.

  **Upgrade note.** Before, a hook sent a credential that had no `allowed_urls` to any URL. After the upgrade such a hook is not called until the credential is stored again with a list. For each hook with a credential in a header:
  1. Find the credential's `allowed_urls` with `CredentialDef op=list`.
  2. If it has none, create it again with the same name and scope, its value, and `allowed_urls` that cover the hook's URL. The value has to be given again, because the list is sealed with it. The hook itself needs no change.
  3. If the hook's URL is `http://`, move it to https. A hook sends no credential over http, not even to a host on `LOOMCYCLE_HTTP_PRIVATE_HOST_ALLOWLIST`.

  A credential with a list no longer resolves as a provider key. If one credential serves both uses, store it under two names.
- **A webhook's verification secret is compared, never sent.** A webhook's `auth.secret: "$cred:<name>"` (and its `previous_secret`) is a tenant-level credential of the webhook's own tenant, which the receiver checks a request's signature or token against. It resolves whatever its list says, so store it with `allowed_urls: []`: then it can verify deliveries and can never be sent anywhere (`Context.help input-webhooks`).
- **A request carrying a restricted credential follows no redirect.** The request's URL was checked; a redirect is the server choosing another one, and an HTTP client forwards most headers to it (a custom header such as `X-API-Key` to any host). So the redirect is refused and the call fails. A request with an unrestricted credential follows redirects as before (a hook never carries one).
- **Rotation keeps the list.** Creating the credential again without `allowed_urls` keeps the list it has; sending a list replaces it. To remove a restriction, delete the credential and create it again.
- **The list cannot be changed apart from the value.** It is stored in the clear, so a listing can show it, and it is part of what the value is sealed with. A row whose list was edited, added or removed outside the tool no longer opens.

A `$ghapp:<name>` App config can be restricted the same way: the minted token then goes only to a covered URL. For a git source the token is also narrowed to the one repository, read-only (`docs/CONFIGURATION.md` §9d.2.1).

### A user name — `username`

`create` takes an optional `username`: the user name sent with the value where a destination takes one. Today that is HTTP basic auth for a git source, which sends `<username>:<value>`. Without one a git source uses a default by kind of host (`docs/CONFIGURATION.md` §9d.2.1); set it when a forge wants a particular name.

- It may not contain `:` (it would split the basic-auth pair) or a control character; at most 256 bytes.
- `get` and `list` show it. It is not a secret.
- **Rotation keeps it.** Creating the credential again without `username` keeps the one it has; `"username": ""` removes it.
- It is stored in the clear and is **not** sealed with the value, unlike `allowed_urls`: changing it cannot send the value anywhere it was not already allowed to go.

## Placing a credential for a user or an agent (operator)

A provisioning server that has just made a person's account at a forge, or an
operator setting up an agent's own forge identity, can store that token where
only that user's runs, or only that agent's runs, resolve it. This is a
**placement**: an ordinary `create`, `delete` or `list` with a `scope_id`
naming the target.

```jsonc
// for the user ana (her runs resolve it as her own $cred:forge)
{"op":"create","scope":"user","scope_id":"ana","name":"forge","value":"<token>",
 "allowed_urls":["https://forge.example/acme"]}

// for the agent orchestrator (its runs resolve it, including runs that act for
// no user, such as a webhook's or a schedule's)
{"op":"create","scope":"agent","scope_id":"orchestrator","name":"forge","value":"<token>",
 "allowed_urls":["https://forge.example/acme"]}

{"op":"list","scope":"user","scope_id":"ana"}            // the placements' metadata
{"op":"delete","scope":"user","scope_id":"ana","name":"forge"}
```

- **Who.** An admin (any tenant, named with `tenant`) or a `substrate:tenant`
  operator in its own tenant, on the HTTP route, the gRPC `CredentialDef` RPC
  or the MCP `credentialdef` tool. **Never inside a run**: a placement from a
  run is refused, whatever the caller. Only `create`, `delete` and `list` take a
  `scope_id`, and only with `scope` `user` or `agent`; only secrets are placed
  (not crypto keys or OAuth credentials).
- **The target must exist.** A user must be in the tenant's users table and not
  erased (`pending` and `disabled` users may be placed for, so the credential is
  ready when the account is enabled). An agent's `scope_id` is its name, as the
  agent scope is keyed everywhere, and it must be a declared or runtime-defined
  agent of the tenant. A target the caller may not name — a member naming
  anyone, a tenant operator naming another tenant — gets the same not-found as
  one that does not exist.
- **`allowed_urls` is required**: a credential placed for someone else always
  names where it may go.
- **No silent overwrite.** A placement over a credential of that name the user
  (or the agent's own runs) wrote is refused with a conflict, and so is a
  placement over another operator's placement; the placer may rotate its own.
  A placer deletes only placements, never the target's own credential. The one
  exception is a credential a former holder of the agent stored: the operator's
  `list` shows it (`former_holder: true`), and `delete` or a placement removes
  it (recorded as `credential_deleted` with `deleted_former_holder`, or
  `credential_placed` with `replaced_former_holder`).
- **`placed_by`.** The row records the placer (its subject), shown in `get` and
  `list`, including the user's own. The user may delete a placed credential, and
  a user's own `create` of the same name replaces it and clears `placed_by`. One
  placed for an agent is replaced or deleted from that agent's runs only when an
  operator started the run.
- **Audit.** Each placement and rotation is recorded as `credential_placed`,
  each removal (by the placer, by the user, or the user's replacing create) as
  `credential_place_deleted`, with the tenant, the scope, the user or agent,
  the name, the placer and the reason, never the value.
- **Access control.** A placement asks `place credential:<scope>:<name>`, owned by
  the target user for user scope. The operator and admin baselines grant it; a
  member's `manage` on `credential:user:*` does not imply it.
- **Snapshots.** A snapshot carries no ordinary credential (their values are
  sealed under this deployment's key), so a placed credential does not travel
  either, and is placed again on the target.

## Lending an agent's credential to the children it starts — `lend_to` (RFC IK)

A run with no person behind it (a webhook's or a schedule's) resolves a
credential for its agent and the tenant only, and a sub-agent inherits that.
So a child never reaches its parent's agent-scope credential: one shared
reviewer started by many per-project orchestrators would fall to the tenant's
identity. `lend_to` lets the parent lend one named credential to the children
it starts.

```json
{"op":"create","scope":"agent","scope_id":"x/orchestrator-alpha","name":"forge_token",
 "value":"…","allowed_urls":["https://git.example.com/"],"lend_to":["x/reviewer"]}
```

- **The grant is on the credential row**, in the parent's agent scope: the
  child agents, by name or `/`-glob (matched as a `spawn:` list is; a leading
  `-` denies). Only an agent-scope secret takes it: `lend_to` on a tenant or
  user credential, a crypto key or an OAuth credential is refused. Each parent's
  credential is its own row, so every per-project orchestrator lends its own
  token, under the same name, to the one shared reviewer.
- **Bounded by the parent's `spawn:` list.** When the child starts, in a run
  with no user scope, and the parent's own `spawn:` list allows it, the child
  records the parent's agent name and the names of the parent's credentials
  whose `lend_to` names it (names only, never values) on its run. A parent with
  no `spawn:` list lends to no one. Only a run tree a webhook or a schedule
  started with no user scope lends (the run carries `lend_eligible`, set at the
  trigger and copied to its sub-agents): a person's run, and everything it
  starts, never does, even once its user scope is withheld because another
  user sent it a turn. A team walk, and every member it starts, is lent
  nothing.
- **Resolution.** For a recorded name the child resolves its own agent scope,
  then the user scope (empty in such runs), then **the parent's agent scope**,
  never the tenant's. Every other name, and every run lent nothing, resolves
  exactly as before. The lookup is in the credential engine, so it holds for
  `$cred:` in MCP headers and hook webhooks, the Git tool, a VolumeDef git
  source, `$ghapp:` App configs and provider-key overrides.
- **A recorded lend that can no longer be used is refused**, not resolved from
  the tenant: the parent's credential deleted, expired, no longer naming the
  child in `lend_to`, or with `allowed_urls` that do not cover the target. The
  credential's own `allowed_urls` apply unchanged.
- **Read at each use.** Removing the child from `lend_to`, deleting the
  credential or letting it expire refuses the child's next use; rotating it
  gives the child the new value. A lend added after the child started does not
  reach it; its next sibling gets it.
- **One level.** A grandchild records its own parent's lends, never its
  grandparent's.
- **Persons are unaffected.** A run with a user scope never records or uses a
  lend.
- **A continuation** of a child's chat starts a new run with no record, so it
  resolves every name as before.
- **Key material** (a `$cred:` used as a KMS credential or a Crypto key name)
  is never lent: a recorded lent name used that way is refused, not taken from
  the tenant. A store fault reading the parent's credential is a refusal too.
- **Resume, restore, compaction and a chat recap** keep the record: it is
  stored on the child's run (`runs.credential_lend`, `runs.lend_eligible`) and
  in snapshots. Pooled MCP sessions are keyed by it, so two children lent the
  same name by different parents never share a session.
- **Who may set it.** Whoever may write the row: the agent for a credential it
  wrote itself (from inside a run that an operator or the agent's holder
  started), the placer for one an operator placed
  for the agent (outside a run). `set_lend_to` changes it without the value:

  ```json
  {"op":"set_lend_to","scope":"agent","scope_id":"x/orchestrator-alpha","name":"forge_token","lend_to":[]}
  ```

  An agent's `set_lend_to` on a credential placed for it is refused; its own
  `create` of the same name, in a run an operator started, replaces the placed
  value and drops the placer's lend. `get` and `list`,
  including the placer's list of placements, return `lend_to`.
- **A rotation can end a lend.** A `create` over an existing value that leaves
  `lend_to` out keeps it, except when another member's run stored that value
  (then `username` starts empty too), or when a member's run set the `lend_to`
  as the agent's holder and someone else, an operator included, rotates. Then
  the lend is gone until it is set again: pass `lend_to` with the rotation, or
  call `set_lend_to` after it. The answer names the children in
  `lend_to_dropped`, and the audit record in `credential_lend_dropped`, with the
  member who had set the lend in `credential_lend_dropped_by`. A child already
  running is refused the credential. **A child started afterwards is not
  refused:** the name is no longer lent to it, so it resolves like any other,
  to the tenant's credential of that name, or for a provider or tool key to the
  operator's, when there is one.
- **`Context op=self`** in the child shows `credentials_lent`: the parent and
  the names, never a value.
- **Audit.** Each use through a lend, or its refusal, is recorded as
  `credential_lent_use` with `credential_agent` (the parent, whose credential
  it is), `delegated_to` (the child) and `credential_run_id`; each change of
  `lend_to` as `credential_lend_set`, before it is made.
- **Not covered.** Paths that resolve at tenant scope by design (MCP tool
  discovery, document peers, outbound webhooks, tenant telemetry) never use a
  lend. A workspace's egress route resolves for the grant fixed when the
  workspace session opened, outside the run, and does not use one either.
- **The risk.** The child holds the parent's token. Only the child's own tool
  list keeps it from using the parent's full authority; lend only to children
  whose tools you would trust with it.

## Using a credential — `$cred:<name>`

Reference a credential by name as `$cred:<name>` in an **http / streamable-http**
MCP server's headers. It's resolved **per request** from the run's identity, with
scope precedence **agent > user > tenant** — so a user's own token shadows a
tenant default:

```yaml
mcp_servers:
  telegram:
    transport: streamable-http
    url: https://your-telegram-mcp.example.com/mcp
    headers:
      Authorization: "Bearer $cred:telegram_bot_token"   # scope: user
```

Now an agent run **on behalf of user A** resolves A's `telegram_bot_token` and
posts to A's channel; user B's run resolves B's — the same pooled server, each
request bound to its own user's token, with zero plaintext in the transcript. An
unresolved `$cred:` ref **refuses the call** — no literal token is ever sent, and
neither is an unauthenticated request. The tool result is classified `business`
and not retryable, so an agent stops instead of retrying a call that cannot
succeed.

**Having a `user_id` is not always enough.** Who started the run decides whether
that user's own credentials are looked up. When they are not, `$cred:` resolves at
agent and tenant scope only, so the tenant's credential of the same name is sent:

| The run was started by | The user's own scope is looked up |
|---|---|
| a token of that user, one an operator minted for them included | yes |
| a schedule whose current version that user or an admin wrote, or one in the operator's yaml | yes |
| a schedule a tenant operator wrote with another user's `user_id` | no |
| a webhook | not by default: its `user_id` can come from the delivery, which the sender writes |
| a webhook an admin set `act_as_user` on | yes, for the active user the delivery names. Whoever holds its signing secret can start the agent as any such user, or only as those in `act_as_users` when that list is set |
| a tenant operator or admin who continues another user's session | no |

A tenant operator who needs a run with a user's own credentials mints a short-lived
token for that user (`POST /v1/_users/{subject}/tokens`) and starts the run with it.

**Listing the server's tools is not a call.** The tool list is shown to the whole
tenant, so discovery resolves `$cred:`, `$oauth:` and `$ghapp:` at **tenant**
scope only: never a user's or an agent's credential, whoever starts it. When the
credential exists only for users or agents, either store one for the tenant too,
or set `discovery: anonymous` on the server if it lists its tools without
sign-in (the headers that name a credential are then left out). Otherwise runs
report `credential_unresolved` and start without its tools. This covers stored
credentials only: a `${run.user_bearer}` or `${run.credentials.<name>}` header
carries the value of the run that starts the discovery, and the whole tenant
sees the list it gets. Details:
[`MCP_INTEGRATION.md` 2.4.1](MCP_INTEGRATION.md#241-whose-credential-lists-a-servers-tools).

> **Per-user tokens require http/streamable-http MCP servers.** A stdio MCP
> server is a pooled, long-lived process whose env is set once at spawn, so it
> can't carry per-user tokens. Use an http MCP server (token as a per-request
> header) for the per-user case.

## Minting a GitHub App token — `$ghapp:<name>`

For **short-lived, repo-scoped** git auth (preferred over a long-lived PAT), store
a **GitHub App** config instead of a token and reference it with `$ghapp:<name>`.
loomcycle mints a fresh installation access token (an RS256 JWT exchanged at
GitHub's installation-token API), caches it until ~5 min before it expires (~1 h
TTL), and substitutes it exactly like `$cred:`. **The App private key never leaves
loomcycle — only the minted, scoped token is ever sent.**

Store the App config as a credential whose value is a JSON object:

```jsonc
// value is a JSON string; app_id/installation_id/private_key are required.
// repositories + permissions are optional and DOWN-SCOPE the minted token.
{
  "app_id": "123456",
  "installation_id": "7654321",
  "private_key": "-----BEGIN RSA PRIVATE KEY-----\n…\n-----END RSA PRIVATE KEY-----\n",
  "repositories": ["my-repo"],
  "permissions": {"contents": "write"},
  "base_url": "https://api.github.com"   // optional; GitHub Enterprise Server, https only
}
```

```jsonc
// create it (the value is the JSON above, as a single JSON-escaped string)
credentialdef  op=create  scope=user  name=my_github_app  value='{"app_id":"123456",…}'
```

Then reference it in an http-MCP header, the same place a `$cred:` would go:

```yaml
headers:
  Authorization: "Bearer $ghapp:my_github_app"
```

An unresolved ref — or a mint failure (bad key, network) — **refuses the call**.
No literal token is ever sent, and neither is a request without it: a peer that
does not authenticate would otherwise serve it anonymously, which is the same
request under a different identity with no error anywhere.

### In the Git tool

The `Git` tool takes the same references for `clone`, `fetch`, `pull`, `push`
and `ls_remote`: `"credential": "$cred:<name>"` or `"$ghapp:<name>"`. The
rules are those of a git-source volume:

- The credential must be **restricted with `allowed_urls`** to URLs covering
  the repository. An unrestricted one is refused: a repository's remote URL
  can be changed by whoever can write its `.git/config`, and the restriction
  is what keeps the token from following it.
- The value is resolved for the run, sent as HTTP basic auth to that one host
  over https, and masked in the transcript. It is never written into
  `.git/config`, into a URL, or into the tool's result.
- `$ghapp:` mints a token for the one repository: `contents: read` for clone,
  fetch, pull and ls_remote, `contents: write` for push. A push is refused
  without asking GitHub when the stored config's `permissions` grant contents
  less than `write`; a config without `permissions` takes what the
  installation was granted.

Since #2051 (RFC FB Phase 1).

## Connecting through OAuth — `$oauth:<name>`

Some MCP servers take no API key: they are protected by OAuth, and every
access token they accept is short-lived. An **OAuth credential** holds such a
connection. Its owner connects it once in a browser: by approving a code
(the OAuth device grant, RFC 8628), or by signing in through the
authorization code flow, the default for a client registered by hand ([below](#a-client-you-registered-yourself--registration-static-and-the-code-flow-rfc-im));
from then on loomcycle refreshes the
access token itself and substitutes it wherever the credential is named as
`$oauth:<name>`, exactly where a `$cred:` value would go. Nobody — the
model, the owner, the operator — sees the access token, the refresh token,
the device code or the authorization code.

Why this and not a `$cred:` holding a token you copied: the server's access
tokens expire in minutes, and every refresh rotates the refresh token. A
copied token stops working almost at once, and two processes refreshing one
grant lose it. loomcycle keeps one refresh in flight per credential (across
replicas too), stores the rotated refresh token before it hands out the new
access token, and moves the credential to `needs_reauth` rather than guess
when anything goes wrong.

**Create** it with `usage: "oauth"` and an `oauth` object naming the
protected resource (the MCP server's https URL):

```jsonc
credentialdef  op=create  scope=user  name=docs-server  usage=oauth
               oauth={"resource": "https://docs.example.com/mcp"}
// optional: "issuer" (when the resource lists more than one authorization
// server), "scopes": [...], "client": {"token_endpoint_auth": "none" |
// "client_secret_basic" | "client_secret_post"}; a client registered by hand
// takes "client": {"registration": "static", "client_id": …} (below)
```

- `allowed_urls` defaults to `[resource]`: the access token is sent only to
  the resource, and a request carrying it follows no redirect.
- Create-only: to change the config, `delete` the credential (its grant is
  revoked first, best effort) and create it again.
- loomcycle discovers the authorization server from the resource's protected
  resource metadata (RFC 9728) and the server's own metadata (RFC 8414). Every
  endpoint must be https on the issuer's or the resource's host. It registers
  itself as a client (RFC 7591, dynamic registration, the default). For the
  device flow it registers as a native client with a loopback redirect it
  never uses, because some servers refuse to register a client that asks for
  the device grant alone; for the code flow it registers its own callback.
  A server that does not let a client register itself takes a
  static client instead (below).

**Connect** it (outside a run — a person has to approve it). A dynamic
client connects by the device flow unless `flow` says `code`:

```jsonc
credentialdef  op=oauth_connect_start  scope=user  name=docs-server
// → {"flow":"device","user_code":"ABCD-EFGH","verification_uri":"https://…","expires_in":299,"interval":5,…}
```

Open `verification_uri`, enter `user_code` and approve. The replica that
served the start polls for the grant; `oauth_connect_status` reports the
state (`pending_connect`, `connected`, `needs_reauth`, `revoked`), the account
it is connected as, when the access token expires and the last error. If that
replica restarted meanwhile, a status check finishes the connect.

**In the Web UI**, the credentials pages (*tenant credentials* for an
operator, *My credentials* for your own) show each OAuth credential's state
(pending connect, connected, needs reauth, disconnected) and the account it
is connected as, with **Connect account** (or **Reconnect**) and
**Disconnect**, which asks first. A connect shows the code with a copy
button and opens the sign-in page in a new tab, then reads the status once
per the server's `interval` (further apart when the server asks it to slow
down) until the credential connects, the server refuses it, or the code
expires. Codes last about 5 minutes and every start replaces the code before
it, so approve the newest one; an expired code offers a new one.

While any OAuth credential the viewer manages is in `needs_reauth` — their
own user-scope ones, and the tenant's when they operate it — a banner above
every Web UI page names it and why, with a **Reconnect** link to the page
that connects it. The banner reads the same credential lists the pages do,
so it never shows another tenant's or another user's credential; the
`oauth_needs_reauth` (or `oauth_connect_failed`) audit event records the
change.

The account (`connected_as`) is display-only and comes from, in order: the
server's userinfo endpoint (when it advertises one and the grant includes
`openid`); else the OpenID Connect `id_token` in the token response, used
only once verified — signed (RS/PS/ES/EdDSA/ML-DSA, never `none` or HS*) by a key
from the `jwks_uri` the server's metadata names on its own or the resource's
https host, issued by that exact issuer to this client, and unexpired (60 s
leeway) — taking `email` (unless `email_verified` is false), else
`preferred_username`, else `sub`; else it stays empty. A grant connected with
no name takes one from the first refresh whose `id_token` verifies. The
`id_token` itself is never stored, logged or returned. A grant connected
before the runtime knew the `jwks_uri` has none sealed: connect it again to
fill `connected_as`. `oauth_disconnect` revokes the
grant at the server (best effort) and clears it here; the registration is
kept for the next connect.

**Use** it where a `$cred:` would go — an MCP server's header, a hook's
webhook header, a trigger's `user_credentials`:

```yaml
headers:
  Authorization: "Bearer $oauth:docs-server"
```

It resolves with the same scope precedence as `$cred:` (agent > user >
tenant), so each user's runs send their own connection. A credential that is
not connected, or needs its owner to connect it again, **refuses the call**;
nothing stands in for it.

A server may still refuse an access token loomcycle has not seen expire —
clock skew, or the token revoked at the server while the grant holds. When an
MCP server answers `401` with `WWW-Authenticate: Bearer error="invalid_token"`,
the client refreshes the credential once (one refresh for every call refused
at the same moment, across replicas too), opens a new MCP session if it held
one, and sends the request **once** more: a refused request was not run, so
sending it again is safe. A second refusal moves the credential to
`needs_reauth` and the call fails, asking its owner to connect it again; the
server is used again as soon as they do, with no restart. Any other `401` is
returned as it is, and a server whose headers name no `$oauth:` is never
retried.

Who may do what:

- create, connect, status, disconnect and delete happen **outside a run**.
- **tenant** scope: an operator, or a principal with `substrate:tenant`;
  **user** scope: the caller's own; **agent** scope: an operator only.
- `oauth_connect_status` asks the `use` verb of the access-control rules, the
  others `manage`.

The ops are `POST /v1/_credentialdef`, the gRPC `CredentialDef` RPC and the
MCP `credentialdef` tool. The TS client has `createOAuthCredential`,
`oauthConnectStart`, `oauthConnectStatus` and `oauthDisconnect`; the Python
client `create_oauth_credential`, `oauth_connect_start`,
`oauth_connect_status` and `oauth_disconnect`.

Not accepted (in this version): a field that takes a whole `$cred:<name>`
reference (`user_bearer`, `api_key_env`, an A2A peer's bearer, a hook's
signing secret, the Git tool's `credential`) does not take `$oauth:`. A
`user_bearer` that names one is refused when the run sends it.

**Snapshots** carry an OAuth credential's settings (resource, issuer,
client registration mode and token endpoint auth, a static client's
`client_id` and `flow`, scopes, `authorize_params`, `allowed_urls`) and
its key, never a secret: no token, device code, code-flow state, dynamic
client registration (client id and secret) or static client secret. It
restores as `needs_reauth` (`pending_connect` if it was
never connected), so its owner only connects it again with
`oauth_connect_start`; a static client with a secret has none on the target,
so its connect is refused until its owner deletes it and creates it again
with the secret. A credential of the same name already on the target is
left alone, with a warning. The restore's missing-credential scan names each
`$oauth:` reference that is missing or not connected on the target.

### A client you registered yourself — `registration: static` and the code flow (RFC IM)

Some authorization servers do not let a client register itself: Google,
Microsoft Entra ID and GitHub issue a client only by hand, in their own
console. For them, create the credential with a **static client**: the
client id (and, for a confidential client, the secret) the console gave you.

```jsonc
credentialdef  op=create  scope=user  name=gdocs  usage=oauth
  oauth={"resource": "https://docsmcp.googleapis.com/mcp/v1",
         "issuer": "https://accounts.google.com",
         "client": {"registration": "static",
                    "client_id": "<id>.apps.googleusercontent.com",
                    "client_secret": "<secret>"},
         "scopes": ["https://www.googleapis.com/auth/documents"],
         "authorize_params": {"access_type": "offline", "prompt": "consent"}}
```

- **`client.client_id`** is required and is not secret: `get` and `list`
  show it, and it is sealed with the rest of the config.
- **`client.client_secret`** is write-only: given at `create`, sealed with the
  per-tenant key, masked in the stored transcript (under any spelling of the
  key), and never returned by `get`, `list`, the audit log or a snapshot. It
  is required unless `client.token_endpoint_auth` is `none` (a public
  client). A static client given a secret and no `token_endpoint_auth` uses
  `client_secret_post` (the secret in the token request body, which every
  server takes); set `client_secret_basic` for a server that wants it in the
  header. `client_id` and `client_secret` are refused on a dynamic client.
- **`oauth.issuer` is required** and pins the authorization server. It must
  still be one the resource's protected-resource metadata lists; one trailing
  `/` on either side does not matter (Google lists
  `https://accounts.google.com/`). The endpoints that issuer's own metadata
  names are then taken on any https host (Google's token endpoint is on
  `oauth2.googleapis.com`), each still through the deployment's outbound
  network guard, and sealed in the credential, so editing the database cannot
  move them. A dynamic client keeps the rule that every endpoint is on the
  issuer's or the resource's host.
- **Never registered.** A static client never calls a registration endpoint
  and never registers again. A token endpoint that answers `invalid_client`
  moves the credential to `needs_reauth` with the reason `invalid_client`:
  the client was deleted, or its secret changed, in the console. Delete the
  credential and create it again with the new one.
- **`client.flow`** fixes how it connects, `code` or `device`. The default is
  `code` for a static client and `device` for a dynamic one.
  `oauth_connect_start` also takes `flow`, for one connect; it must agree
  with a flow the config fixes.
- **The code flow with a dynamic client** (`client.flow: code`) needs
  `LOOMCYCLE_PUBLIC_URL`, like a static one. loomcycle registers the callback
  below as the client's redirect URI by itself, and registers again when the
  client was registered for the device flow or under another public URL. The
  server's authorization endpoint must be on the issuer's or the resource's
  host; otherwise the code flow is refused and the device flow still works.
- **`oauth.authorize_params`** adds parameters to the code flow's
  authorization URL, from a fixed list only: `access_type`, `prompt`,
  `include_granted_scopes`, `login_hint` and `hd`, each 1 to 256 printable
  ASCII characters. Any other key is refused at create. Google returns a
  refresh token only for `{"access_type": "offline", "prompt": "consent"}`:
  without them the credential connects, then needs connecting again when the
  first access token expires, an hour later.

**The redirect URI.** The code flow returns the browser to
`<LOOMCYCLE_PUBLIC_URL>/v1/_oauth/credential/callback`. Register that exact
URL with the client in the provider's console (for Google: an OAuth client
of type *Web application*, under *Authorized redirect URIs*). `create`,
`get`, `list` and `oauth_connect_status` show it on a static credential as
`oauth.redirect_uri`. A deployment without `LOOMCYCLE_PUBLIC_URL` shows none,
and refuses a code-flow connect, naming the setting.

**Connect** it (outside a run, as every connect):

```jsonc
credentialdef  op=oauth_connect_start  scope=user  name=gdocs
// → {"flow":"code","status":"pending_connect","authorization_url":"https://accounts.google.com/…",
//    "expires_in":600,"redirect_uri":"https://loomcycle.example.com/v1/_oauth/credential/callback",…}
```

1. Open `authorization_url` in a browser **signed in to the loomcycle Web UI
   as the person who called `oauth_connect_start`** (the same tenant and
   subject).
2. Sign in to the provider and approve. For an app Google has not verified,
   Google first shows an "unverified app" warning (*Advanced*, then
   continue).
3. The provider sends the browser back to loomcycle, which shows a short
   confirmation page. Confirm. loomcycle exchanges the code, stores the grant
   and sends the browser to the Web UI's credentials page (*tenant
   credentials* for a tenant credential, *My credentials* for your own).

`oauth_connect_status` then reports `connected`. The link works once and for
10 minutes, and a new `oauth_connect_start` replaces it.

**Why the confirmation step.** The return from the provider is a cross-site
redirect, which carries no Web UI session (its cookie is `SameSite=Strict`).
The confirmation page's POST is same-origin, so it carries the session, and
loomcycle stores the grant only when that session's principal is the one
who started the connect. So nobody else can complete your connect with their
account, and you cannot complete theirs (OAuth login CSRF). It follows that:

- A code-flow connect must be started by an authenticated principal, one a
  Web UI session can be: from the Web UI, or with the token you sign in to
  it with. In open mode (no authentication) it is refused at the start. Only
  the principal counts, never a run's `user_id`.
- A POST from another origin is refused before anything is read; the link
  still works.
- A POST with no session, a session still waiting for approval, or another
  person's session is refused: the link is spent, nothing is stored, and the
  credential moves to `needs_reauth` with the reason. Start again.

**What is never shown.** Every code flow uses PKCE (S256), even with a
client secret. The verifier and the one-time `state` are sealed in the
credential. Neither callback page shows the code, the state or a token, and
both answer with `Cache-Control: no-store` and `Referrer-Policy: no-referrer`.

**Refusals.** A callback that stores nothing shows an error page and writes
an `oauth_refused` audit line with one reason, never a code, a state or a
token. Every reason but `state_unknown` also moves the credential to
`needs_reauth`, with the reason as its last error (`oauth_connect_failed`).

| reason | meaning |
|---|---|
| `state_unknown` | the link is not one loomcycle issued, or was already used or replaced |
| `state_expired` | more than 10 minutes passed since the start |
| `authorization_refused` | the provider sent an error back: you declined, or it refused the request |
| `session_mismatch` | the confirmation came with no Web UI session, a pending one, or another person's |
| `exchange_failed` | the provider's token endpoint refused the code |

`oauth_connect_start` audit lines record the flow (`oauth_flow`).

For Google Docs end to end (the Cloud project, the consent screen, the
client, this credential and the MCP server's two headers), see
[DOCUMENTS.md, "Sync with a Google Doc"](documents/sync-google-docs.md#sync-with-a-google-doc).

#### A static client in the Web UI

On the credentials pages (*tenant credentials*, *My credentials*), choose
**+ New**, then **OAuth connection**. Under *client* pick *static*, then fill
in the issuer, the client ID and the client secret. The secret is write-only:
the page never shows it again, and clears it on every submit, so type it
again if the create is refused. *Authorization parameters* are offered for
the code flow only; for Google add `access_type` = `offline` and `prompt` =
`consent` (the form names them but does not fill them in). The settings
cannot be changed later: delete the credential and create it again.

The new credential then opens, showing its client ID and, for the code flow,
the redirect URI with a **copy redirect URI** button. Register that URI with
the provider before connecting. None is shown when the deployment has no
`LOOMCYCLE_PUBLIC_URL`.

**Connect account** (or **Reconnect**) opens the provider's sign-in page in a
new tab, with a link in case the browser blocked the tab. Approve there, then
confirm on the loomcycle page the provider sends you back to, in that same
browser; the credentials page waits until the credential connects or the
connect fails. The sign-in lasts 10 minutes; **Sign in again** starts a new
one.

## Overriding a provider / tool API key by its env-var name

Some credentials aren't referenced with `$cred:` — they **override the operator's
host key automatically**, keyed by the credential's *name*. Store a credential
**named after the well-known env var** and loomcycle uses it for that
tenant/user's requests, falling back to the operator's key when absent (not when expired — see Expiry above). Scope
precedence is the same **agent > user > tenant**, and the key stays runtime-side —
the model never sees it.

| Store a credential named | …and it overrides the host key for |
|--------------------------|------------------------------------|
| `ANTHROPIC_API_KEY`      | Anthropic LLM calls                |
| `OPENAI_API_KEY`         | OpenAI LLM calls                   |
| `DEEPSEEK_API_KEY`       | DeepSeek LLM calls                 |
| `GEMINI_API_KEY`         | Gemini LLM calls                   |
| `OLLAMA_API_KEY`         | hosted ollama.com LLM calls        |
| `BRAVE_API_KEY`          | the `WebSearch` tool               |

So a tenant that stores its own `ANTHROPIC_API_KEY` (scope `tenant`) has every
run in that tenant bill Anthropic to **its** key; a single user that stores one
(scope `user`) shadows the tenant default for **that user's** runs only. A tenant
with no override transparently uses the operator's host key. A `BRAVE_API_KEY`
credential even lets a tenant search on its own Brave quota when the operator set
no host key at all.

```jsonc
// as a substrate:tenant operator, over MCP or HTTP
credentialdef  op=create  scope=tenant  name=ANTHROPIC_API_KEY  value=sk-ant-…
```

> A provider key override follows the vendor: a provider on the `openai` (or
> `anthropic`, `gemini`, `deepseek`, `ollama`) driver that points at some other
> host and names no `api_key_env` takes no `OPENAI_API_KEY` override (it calls
> with no key), so a tenant's own vendor key never reaches an operator's
> self-hosted server. A provider that names its `api_key_env` takes overrides
> under that name, wherever it points.
>
> This override happens only on the **inference / tool request** path.
> Model-*availability* probes stay on the operator key (which models are reachable
> is an operator concern), and `ollama-local` is unauthenticated so it never takes
> an override.

## Into a shell — `Bash` and Bashbox host commands

> **Removed in v1.172.0.** `LOOMCYCLE_BASH_ALLOWED_CREDS`, `LOOMCYCLE_BASHBOX_FALLBACK_ALLOWED_CREDS` and the `shell_credentials` agent field went with the `Bash` and Bashbox tools (RFC GW P15). Each variable, still set, refuses the start, and so does `shell_credentials` on a yaml or markdown agent; a stored definition that holds the field runs without it.

No credential reaches a shell any more. A script in a workspace reaches an API through an egress route with a credential (`workspace.egress.routes`, or a tenant's `EgressRouteDef`): the core adds the credential to the request on the way out, and the workspace's session never holds it. For repository work, open a git workspace with the credential (`Workspace op=open repo=… credential="$cred:<name>"`), use the `Git` tool (see "In the Git tool" above), or a git-source volume for a single commit. [MIGRATING-FROM-BASH.md](MIGRATING-FROM-BASH.md#shell_credentials) maps each across, and [WORKSPACES.md](WORKSPACES.md) covers egress routes.

## Crypto keys and the `Crypto` tool

A credential can also be a **crypto key** (`usage: crypto`): a key the `Crypto` tool uses to encrypt, decrypt, sign, verify, MAC or make one-time codes. Its material is never shown — not when it is generated, not to the agent that uses it, not in `get` or `list`. A crypto key is never sent anywhere either: `$cred:<name>` refuses it on every path (MCP headers, provider keys), and does not fall back to a same-named credential in a wider scope.

```yaml
agents:
  invoice-bot:
    tools: [Crypto]
    crypto_scopes: [tenant, run]   # which keys the agent may use: agent, user, tenant, run
```

**Making and managing keys** (CredentialDef ops):

| op | What it does |
|---|---|
| `generate` | makes a new key of `key_type` from the runtime's random source; nobody ever sees it |
| `create` with `usage: crypto` | imports existing key material (`value`, with `key_encoding` raw / base64 / hex / base32 / pem) |
| `rotate` | adds a new current version (generated, or from `value`) |
| `set_min_version` | retires every version below it; it only goes up, at most to current+1 (every version retired) |
| `delete_version` | deletes a retired version |
| `delete` | refused while any version is unretired: retire them all first |
| `export_key` / `import_key` | moves a key to another deployment, encrypted under a passphrase of at least 16 characters; an operator only, outside any run |

Requests that change one key at the same moment, on one replica or on several, are applied one after the other: two rotations add two versions, and neither is lost. A request that keeps losing to others answers that the credential is being changed; send it again. The same holds for `create` and `delete` of an ordinary credential.

`key_type` is one of `aes-256-gcm`, `xchacha20-poly1305` (encrypt / decrypt), `hmac-sha256`, `hmac-sha512` (MAC, JWS), `ml-dsa-44` / `-65` / `-87` (post-quantum: sign / verify, public key), `ed25519`, `ecdsa-p256`, `rsa-pss-2048` / `-3072` / `-4096` (the same, not post-quantum), `mlkem768-x25519`, `mlkem1024-p384` (post-quantum: encrypt to the key's own public half, decrypt, public key), `x25519`, `rsa-oaep-2048` / `-3072` / `-4096` (the same as a JWE, not post-quantum), `totp` (one-time codes), and `mlkem768`, `mlkem1024` for a key in AWS KMS only (see below). An RSA key either signs or decrypts, never both. It is fixed for the key's life and sealed into every version, so it cannot be changed behind the engine's back.

**Post-quantum encryption.** A quantum computer large enough would open anything encrypted to an RSA or elliptic-curve public key, including data someone copies today. Use `mlkem768-x25519` (or `mlkem1024-p384` where a policy asks for the higher level) for new recipient keys. Both are hybrids: ML-KEM (FIPS 203) combined with an elliptic curve, so a ciphertext is safe while either one holds. Such a key seals an ordinary envelope, with `context`; `format: jwe` makes a JWE with the `HPKE-9` / `HPKE-10` algorithms of the IETF draft `draft-ietf-jose-hpke-pq-pqt`. That JWE form is a **preview**: few other systems read it, and the names may change before the draft is final (loomcycle will go on reading what it wrote). These keys have a JWK and no PEM form. Google Cloud KMS can hold an `mlkem768-x25519` key; no KMS here holds an `mlkem1024-p384` one. AWS KMS has ML-KEM without the curve, as `mlkem768` and `mlkem1024` (see below). Symmetric keys (AES-256, XChaCha20, HMAC) are already safe.

Encrypting to a public key does not say **who** encrypted: anyone with the public key can make a valid ciphertext, `context` included. With an `mlkem` key, `context` ties a value to its record but does not prove the value is yours, as it does with an AES key only your deployment holds, and `rewrap` to an AES key does not add that proof. So keep `aes-256-gcm` for data you both write and read, where a planted value would matter, and use an `mlkem` key when someone without the secret must be able to encrypt to you.

**Post-quantum signatures.** A quantum computer could forge an `ed25519`, `ecdsa-p256` or `rsa-pss` signature. That matters for a signature that must hold for years, less for one checked at once. Use `ml-dsa-65` (ML-DSA, FIPS 204) for new signing keys; `ml-dsa-44` is smaller and `ml-dsa-87` is the highest level. `sign` makes a raw signature with an empty FIPS 204 context, or a JWS with `ML-DSA-65` and so on (RFC 9964); the public key comes as PEM and as a JWK of type `AKP`. An imported private key is the 32-byte seed, or a PKCS#8 PEM in seed form (with OpenSSL 3.5: `openssl genpkey -algorithm ML-DSA-65 -provparam ml-dsa.output_formats=seed-only`; its default file also holds the expanded key and is refused). **Signatures are large:** 2,420, 3,309 and 4,627 bytes, against 64 for Ed25519, so a JWS can pass the header limit of some proxies (often 8 KB). Check first that the other side can verify ML-DSA. Git hosts cannot, so commit signing stays on `ed25519`. Vault Transit, AWS KMS and Google Cloud KMS can hold such a key (see below).

To move data off an `x25519` or `rsa-oaep` key: `generate` an `mlkem768-x25519` key, then call `rewrap` with `to_key` for each ciphertext. The plaintext never leaves the runtime, the call needs the crypto scopes of both keys, and each key gets its own audit record. `list` marks every key of a type that is not quantum-safe with `quantum_vulnerable: true`, and so does the Web UI.

`crypto.post_quantum` in the config sets the policy:

| value | effect |
|---|---|
| `allow` | nothing is refused and nothing warns |
| `warn` (default) | making a key of an old type succeeds with a `warning` that names the replacement |
| `require` | refuses to generate, import with `create`, reference in a KMS or rotate a key of a type that is not quantum-safe, and to `encrypt` or `sign` with one. `decrypt`, `verify`, `public_key`, `rewrap` with `to_key`, and `import_key` go on working, so existing data stays readable. The Git tool's `sign_key` is refused, because Git hosts accept no post-quantum signature |

The policy covers keys stored here for the Crypto and Git tools. It does not change the keys of loomcycle's own sign-in and OpenID provider, or TLS.

`loomcycle doctor` counts the stored keys of each old type (it opens the store read-only and reads only the types), and says which key exchange each configured provider's TLS uses, so you can see whether recorded traffic to it would be safe.

Inside a run, an agent creates and changes crypto keys **only in its own agent scope**, and only when an operator or the agent's holder started the run; tenant and user keys are made by an operator or the user, outside a run. Snapshots never carry credentials (an OAuth credential's settings aside), crypto keys included: move a key with `export_key` / `import_key`.

**Using keys.** The `Crypto` tool takes a crypto key by name (`key`), an ordinary credential as key material (`cred`, with its `key_type`; one restricted by `allowed_urls` is refused), or a credential the run's caller passed (`run`). An agent may use only the scopes its `crypto_scopes` grants; with none it can still `hash` and make `random` values. Unlike a `$cred:` secret, where a narrower scope wins, a key name has **no precedence**: a `key` is used only when exactly one of the run's scopes holds a crypto key of that name, and a `cred` only when exactly one holds an ordinary credential of that name (the other kind is ignored either way). When more than one does, the call is refused until it names the scope with `key_scope` (`agent`, `user` or `tenant`), so a key or secret someone stores under another's name can never stand in for it (a user's own value under the tenant's webhook-secret name would otherwise verify MACs they forged). CredentialDef also refuses to create a crypto key under a name another scope the caller sees already holds as one. An envelope records its key's kind and scope (`lcx1:kt:` crypto key in tenant scope, `ku` user, `ka` agent; `ct` / `cu` / `ca` for an ordinary credential; `r` for a run credential), and that is part of the associated data, so a ciphertext decrypts only with the key of the scope that sealed it; a same-named key that appears later can neither open it nor block it. Decrypt and verify failures never say why. `decrypt` with `sensitive: true` keeps the plaintext out of the stored transcript, and the plaintext an agent encrypts is never stored. Every keyed op and every key change is written to the audit log (`LOOMCYCLE_AUDIT_LOG_PATH`), never with data or key material.

**Public keys, passwords, and data the agent never sees.** `encrypt` with `public_key` seals a value to someone else's `mlkem` (JWK), X25519 or RSA key as a JWE (RFC 7516) that only they can open; like `verify` with `public_key`, it holds no key and needs no crypto scope. An `aes-256-gcm` key can produce a JWE too (`format: jwe`). `hash_password` / `verify_password` store and check passwords with Argon2id; the password is masked from the stored transcript. Inside a run, `from` and `to` read an op's input from, and write its output to, a volume file (`volume:<path>`), a Memory key (`memory:<scope>/<key>`), a document chunk (`document:<scope>/<chunk_id>`) or a file in a workspace the run opened (`workspace:<name>:<path>`, RFC GW P2), so the data never passes through the model. The run needs the matching tool (`Read`, `Write`, `Memory`, `Document`), gets exactly that tool's access, and the tool's pre-hooks judge the call; a workspace file needs the agent's `workspace` grant (`read` / `write`) instead, and the `Workspace` pre-hooks judge it as `{op, name, path, via: "Crypto"}`. References are refused on the operator API.

**Keys held in an external KMS.** A crypto key can reference a key held in **HashiCorp Vault Transit, AWS KMS or Google Cloud KMS** instead of material stored here: `create` with `usage: crypto`, `key_type`, `backend` (`vault`, `aws_kms` or `gcp_kms`) and an `external` object. loomcycle stores only the reference and never holds the material; every Crypto operation on the key is a call to the KMS. The KMS is asked at `create` that the key exists, is enabled and is of `key_type` (for a Google MAC key pinned to one version, only that the key exists and its type).

| backend | `external` fields |
|---|---|
| `vault` | `address` (https; its host must be on `LOOMCYCLE_HTTP_HOST_ALLOWLIST` or `LOOMCYCLE_HTTP_PRIVATE_HOST_ALLOWLIST`, checked at create and at every use, and dialled through the SSRF guard), `key` (the Transit key), `mount` (default `transit`), `namespace`, `token` |
| `aws_kms` | `region`, `key_id` (key id, key ARN, `alias/<name>` or alias ARN), `access_key_id`, `secret_access_key`, `session_token` |
| `gcp_kms` | `key` (`projects/<p>/locations/<l>/keyRings/<r>/cryptoKeys/<k>`, optionally `/cryptoKeyVersions/<n>` for any type but `aes-256-gcm`), `service_account` (a service-account key JSON) |

The credential fields are `$cred:<name>` references to ordinary credentials in **the key's own scope**: a user's key runs on that user's KMS credentials and a tenant's on the tenant's, never the other's (a reference to one with `allowed_urls` is refused). The reference is sealed with the key's usage, type and backend, so editing any of them in the database leaves the key unusable rather than pointed elsewhere. Such keys are added by an operator or the user, outside a run. They behave like any crypto key: the envelope carries the KMS's ciphertext and its version (0 for AWS, which has none), `context` reaches the KMS as associated data (Vault `associated_data`, the AWS encryption context, Google's additional authenticated data), and an `rsa-oaep` key encrypts as a JWE to the public key the KMS publishes. An ML-KEM key is the exception to the first two: see below. An `aes-256-gcm` KMS key has no JWE form, and `ed25519` is Vault only. Rotate and retire such a key in the KMS: `rotate`, `set_min_version`, `delete_version` and `export_key` refuse it, and `delete` removes only the reference. A KMS that is down is a `transient` error and one that refuses the credentials a `permission` error, naming the KMS and at most an HTTP status, never its response.

**Post-quantum keys in a KMS.** Make the key in the KMS first, then reference it:

| `key_type` | Vault Transit | AWS KMS | Google Cloud KMS |
|---|---|---|---|
| `ml-dsa-44`, `-65`, `-87` | Enterprise: `type=ml-dsa` with `parameter_set` `44`, `65` or `87`. OpenBao 2.7 and later: `type=mldsa-65` and so on | key spec `ML_DSA_65` and so on, usage `SIGN_VERIFY` | algorithm `PQ_SIGN_ML_DSA_65` and so on (the `_EXTERNAL_MU` names too) |
| `mlkem768-x25519` | no | no | algorithm `KEM_XWING` (Google lists it as a preview) |
| `mlkem1024-p384` | no | no | no |
| `mlkem768`, `mlkem1024` (ML-KEM without an elliptic curve) | no | key spec `ML_KEM_768` or `ML_KEM_1024`, usage `ENCAPSULATE_DECAPSULATE` | no |

- Signatures are pure ML-DSA with an empty context, the same as a key held here makes. Data past the KMS's message size (4 KB at AWS, 64 KB at Google) is hashed here into the 64-byte value FIPS 204 calls the external mu, and the signature comes out the same. At AWS that needs `kms:GetPublicKey` besides `kms:Sign`; at Google `viewPublicKey`.
- Vault's documentation does not say which form of ML-DSA its Enterprise edition signs. So every signature it returns is checked with the key's public half before you get it, and one in another form is refused.
- With an `mlkem768-x25519` key, Google does only the key decapsulation (`useToDecapsulate`); the data itself is encrypted and decrypted here and is never sent to Google, `context` included. Such a key gives the same envelopes, raw ciphertexts and JWEs as one held here.
- An `mlkem768` or `mlkem1024` key works the same way with AWS (`kms:Decapsulate` to decrypt, `kms:GetPublicKey` to encrypt, `kms:DescribeKey` at `create`), and its JWE uses `HPKE-12` or `HPKE-13` of the same draft. **It has no elliptic curve beside ML-KEM:** if a flaw is found in ML-KEM, what was sealed to it is open, where a hybrid would still hold. Use it when the key must be in AWS KMS; otherwise use `mlkem768-x25519`. These two types exist only for AWS: they cannot be generated or imported, and `encrypt` with `public_key` does not take one. Every `encrypt` asks AWS for the public key, so a moved alias takes effect at once and a key scheduled for deletion is refused. AWS still gives the public key of a **disabled** key: `encrypt` goes on working, and `decrypt` works again once you enable the key. If you move an alias, what the old key encrypted no longer opens under it. AWS does not offer ML-KEM in its China regions.
- Cloud KMS lists both kinds of key under software protection only, not HSM.

**Outside a run.** `POST /v1/_crypto` runs the same operations for an operator or a service: a backend that encrypts a field before writing it to its own database, or checks a partner's webhook signature. The body is the `Crypto` tool's input and the answer is its result, with the same envelope and associated data, so a value one side encrypts the other decrypts. It needs `substrate:tenant`; a tenant's members are refused, because decrypting with the tenant's keys would let them read whatever the tenant sealed. A call uses its token's tenant keys and its own subject's user keys, never an agent's, and there are no run credentials outside a run. An admin may name another tenant with a top-level `tenant`, and then uses that tenant's keys only. Each call takes one from the token's run rate when the token has one (`429` with `Retry-After` past it); the per-run op budget does not apply. The audit record names the caller as the actor and the key's tenant as the target. The same operation is the gRPC `Crypto` RPC, the MCP `crypto` tool and `crypto()` in the TS and Python clients, and the route is in the OpenAPI contract (`/v1/openapi.yaml`).

```bash
curl -s -X POST "$LOOMCYCLE/v1/_crypto" -H "Authorization: Bearer $TOKEN" \
  -d '{"op":"encrypt","key":"invoice-fields","plaintext":"4111 1111 1111 1111","context":"invoice:1234"}'
# → {"ciphertext":"lcx1:kt:invoice-fields:3:…","key_version":3}
```

Each data argument of a Crypto call is capped at 1 MiB, and a run may make
100 Crypto calls (the operator API is not counted).

| Env var | Default | Meaning |
|---|---|---|
| `LOOMCYCLE_KMS_VAULT_ALLOW_HTTP` | off | `1` admits a plain-http Vault address (a dev server) |

`/metrics` reports `loomcycle_crypto_ops_total{op, outcome}`. The tool's own help (`Context op=help topic=Crypto`) documents each operation.

## Limitations / roadmap

- Tenants can't set host env, so a `$cred:` value must be provisioned as a
  CredentialDef (above), not a `${LOOMCYCLE_*}` ref.
- The provider-key override attributes spend to the run's tenant/user identity;
  per-key usage **accounting / limits** (audit + report + cap per scope) is the
  next step, tracked separately.
- External backends (Vault / AWS SM / GCP SM / 1Password) — interface locked,
  implementation is RFC AR Phase 4.
- A bundled search/messaging MCP catalog is a follow-on (RFC AR).
