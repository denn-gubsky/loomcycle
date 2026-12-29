---
name: credentials
description: Credentials — the CredentialDef encrypted secret store (per tenant/user/agent) and $cred:<name> consumption, so a tenant's own API keys/tokens reach tools without hard-coding secrets in configs or prompts.
aliases: [credential, credentialdef, cred]
---
`CredentialDef` is a durable, **encrypted** store of named secrets (API keys,
tokens, passwords) that tools resolve at call time — so a tenant's own keys reach
the runtime without ever appearing in a config file, a prompt, or a transcript.

## Storing a credential

Use the `CredentialDef` tool: `op=create` a named secret at a **scope**, `op=get`
(metadata only — never the plaintext), `op=list`, `op=delete`. Each credential is
keyed by `(scope, name)`:
- `agent` — visible only to that agent, and used by **everyone's** runs of it.
  A run changes one only when an operator started it, or the member who holds
  the agent did (who made its active version active, outside a run). Otherwise
  pass `scope: "user"`, or ask an operator to place it for the agent. One a
  former holder stored is refused at use (`former_holder: true` in `list`), and
  so is a child's use through a `lend_to` one set (`lend_former_holder: true`);
  an operator deletes it outside a run with `scope_id`, which works only while
  the agent exists (a retired agent's credential stays until the name is back);
- `user` — the end-user behind the run;
- `tenant` — shared across the tenant. Only an operator, or a run an operator
  started, creates, changes or deletes one; anyone else may use it by name.

Secrets are encrypted at rest with a per-tenant key derived from the server's
master key; resolution is tenant-isolated (one tenant can never read another's).
A server without the master key configured can store nothing and resolves
nothing. A credential that is stored but cannot be decrypted (no master key,
a key changed without keeping the previous one, a wrong key, a corrupt row) is never
replaced by anything else: a provider call naming it fails instead of using
the operator's key, a header or webhook secret refuses the call. Only a name with no stored credential falls
back.

Every change made through `CredentialDef` is written to the audit trail before
it is made, by whom and in which run, never the value: `credential_set`,
`credential_deleted`, and for keys and OAuth credentials `crypto_key_*` and
`oauth_*`. A change whose record cannot be written is refused with
`audit_unavailable`: nothing changed, so send it again later.

### When the operator changes the master key

The operator keeps the old key as `LOOMCYCLE_SECRET_KEY_PREVIOUS`, so stored
credentials keep opening. `loomcycle secrets reseal` (on the server's host) moves
them, Crypto keys, authenticator secrets and signing keys to the new key.
`loomcycle secrets status` says what still needs the old one: also tokens,
passwords and recovery codes, which move only when people use them or make new
ones, and audit signatures, which this release cannot move. The old key can go
only when it says so. `GET /v1/_secrets/status` gives an admin the counts.

### A credential placed for you

An operator can place a credential in a user's or an agent's scope from outside
any run (a placement): it carries `placed_by` in `get` and `list`, and resolves
for that user's or agent's runs as their own. A user may delete it, and its own
`create` of the same name replaces it. One placed for an agent is replaced or
deleted from the agent's runs only when an operator started the run. A run can
never place one: `scope_id` in a call made inside a run is refused.

### Lending your credential to the agents you start — `lend_to`

An agent-scope secret can name the child agents it is lent to: `lend_to` on
`op=create` (names or `/`-globs; a leading `-` denies), or `op=set_lend_to`
(`scope: "agent"`, `name`, `lend_to`) to change it without the value. In a run
with no person behind it (a webhook's or a schedule's), a child you start that
your `spawn:` list allows records, at its start, which of your credentials name
it. For those names it resolves its own agent scope first, then yours, never
the tenant's: if your credential is gone, expired, no longer names it, or its
`allowed_urls` do not cover where it is going, the child's use is refused. A
lend added after the child started does not reach it; a grandchild never
resolves through you. `Context op=self` in the child lists `credentials_lent`
(your name and the names, never values). Only whoever may write the credential
sets `lend_to`: you, for one you wrote, in a run that may change it; for one an operator placed for you,
only that operator, from outside a run. `lend_to` on a tenant or user
credential, a crypto key or an OAuth credential is refused.

### Restricting where a credential may be sent — `allowed_urls`

`op=create` takes an optional `allowed_urls`: the https URLs the value may be
sent to, and http URLs on the operator's private hosts.

```json
{"op": "create", "name": "repo-acme-app", "value": "<token>",
 "allowed_urls": ["https://github.com/acme/app"]}
```

- An entry covers that URL and everything under it, compared by host and by
  whole path segments. `https://github.com/acme/app` covers
  `https://github.com/acme/app.git` and does not cover
  `https://github.com/acme/app-fork` or `https://github.com/acme`.
- Entries must be plain https URLs: no user or password, no query, no
  fragment. `get` and `list` show them in a canonical form.
- An entry may be **http** only for a host on the operator's
  `LOOMCYCLE_HTTP_PRIVATE_HOST_ALLOWLIST`: a name the list names exactly (a
  suffix entry does not qualify), or an IP address inside a listed range
  (only that under `cidr_only`). A refusal names the host. http and https
  entries never cover each other, every send rechecks the list, and an http
  send must connect to a private address, never through a proxy. Only an MCP
  server's header is sent over http; other uses stay https-only. The value
  travels unencrypted on that network.
- **Left out**: no restriction, but a hook's webhook header does not send such
  a credential: it needs a list that covers the hook's `url`. **An empty list `[]`**: the value
  is sent nowhere. It can still be compared against, which is what a webhook
  signing secret needs.
- **A restricted credential is given only where the destination is known
  and covered:** an MCP server's header (the server's URL), a hook's webhook
  header (the callback URL), a remote memory backend's or document source's
  key (its `base_url`), and a git source (the repository URL). It does
  **not** resolve as a provider key: that names no destination. Nothing is
  used in its place either: the provider call fails instead of taking the
  operator's key.
- A request carrying a restricted credential **follows no redirect**: the
  redirect is refused and the call fails.
- Creating the credential again without `allowed_urls` (a rotation) **keeps
  the list it has**. Sending a list replaces it. To remove a restriction,
  delete the credential and create it again.
- The list is sealed together with the value. A row whose list was changed
  outside the tool no longer opens.

### Expiry — `expires_at`

`op=create` takes an optional RFC3339 `expires_at` (it must be in the future),
and it is **enforced**: from that instant on the credential is refused wherever
it is referenced (a `$cred:` header, a peer or git key, a `$ghapp:` App config, a
webhook verification secret, a provider key override).
An expired credential is never
replaced by anything else: not by a same-named credential in a wider scope, not
and not by the operator's provider key (the call fails, naming the
credential). `get` and `list` keep showing it, with
`"expired": true`. Rotate it by creating it again with the same name; a create
without `expires_at` clears the expiry.

### A user name — `username`

`op=create` takes an optional `username`: the user name sent with the value
where a destination takes one, today HTTP basic auth for a git source.
Without it a git source uses a default for the kind of host. It may not
contain `:` or a control character. A rotation without `username` keeps the
stored one; `"username": ""` removes it. `get` and `list` show it.

## Consuming a credential — `$cred:<name>`

Where a tool field accepts a `$cred:<name>` token, the runtime substitutes the
resolved secret for **this run's identity** (checking `agent`, then `user`, then
`tenant` scope) just before the call — the model only ever sees the placeholder.
Today `$cred:` is honored in the HTTP-MCP client (e.g. an `Authorization` header
for a per-user Slack/Telegram/HTTP MCP server), in an A2A peer's credential, and
in a webhook's or a schedule's `user_credentials` and `user_bearer`. A
workspace reaches an API with one through an egress route, and a git
workspace opens with one: no credential reaches a shell. A tool that can't resolve a `$cred:` token
drops it or refuses the call rather than sending a literal placeholder
downstream.

**A run a trigger started skips the `user` scope unless its author could act as
that user.** A webhook's run never uses it: its user can come from the
delivery, and the delivery's sender is not that user. A schedule's run uses it
only when the schedule was written by an operator, or by its own `user_id` —
otherwise whoever wrote a schedule for someone could have it send that person's
credentials. Such a run resolves for its agent, then the tenant — for a
`$cred:` reference and a provider key overridden by its env-var name alike. A `user_bearer` always resolves at tenant
level. A chat a trigger started keeps that rule when it is continued.

**Work someone else sends into a user's run skips that user's `user` scope.**
Any member of a tenant may continue another member's chat, send a message to
their live run, retune it, reject it with feedback, compact or recap it, or
edit or start their configured run — the work still runs as the chat's user,
but from then on without that user's own stored credentials: what the other
person typed must not be acted on with the user's keys. Sub-agents the run
starts afterwards, and resident sub-agents it sends to afterwards, are held to
the same rule. An admin with another subject counts as someone else. The
credentials the sender passes on their own request (`user_credentials`,
`user_bearer`) still reach the run. Two callers are treated as the chat's
user: a request with no token (open mode), and the legacy
`LOOMCYCLE_AUTH_TOKEN`, which is how an integration serving its own users
speaks for them, naming the user on each request.

A remote memory backend or document source can name its peer key as
`api_key_env: "$cred:<name>"`. That one works differently: it resolves only a
**tenant**-scope credential, in the tenant that owns the definition, never a
user's or agent's credential and never the calling run's tenant. If it does not
resolve, the call to the peer fails and nothing is sent.

## Connected through OAuth — `$oauth:<name>`

For an MCP server protected by OAuth, store an **OAuth credential**: `create`
with `usage: "oauth"` and `oauth: {"resource": "<the server's https URL>"}`
(optional `issuer`, `scopes`, `client.token_endpoint_auth`; a client
registered by hand: below). `allowed_urls`
defaults to `[resource]`. It is create-only: delete it and create it again to
change it (delete revokes its grant first).

Its owner connects it **outside a run**: `op=oauth_connect_start` returns a
`user_code` and a `verification_uri` to open and approve (never the device
code), or for the code flow an `authorization_url` (below); `op=oauth_connect_status` reports the state (`pending_connect`,
`connected`, `needs_reauth`, `revoked`), `connected_as` and when the access
token expires; `op=oauth_disconnect` revokes the grant and clears it.
`connected_as` names the account from the server's userinfo, else from a
verified OpenID Connect `id_token` (signed by a key from the issuer's own
`jwks_uri`, for this client, unexpired): its `email`, else
`preferred_username`, else `sub`; else it is empty. Tenant
scope needs an operator or `substrate:tenant`, agent scope an operator; user
scope is your own.

In the Web UI, the credentials pages (tenant credentials, and My credentials
for your own) show each OAuth credential's state and account, with **Connect
account** / **Reconnect** and **Disconnect**. A connect shows the code, a
copy button and the sign-in link, then waits until it connects. Codes last
about 5 minutes, and a new connect replaces the code before it, so approve
the newest one. While any OAuth credential you manage is in `needs_reauth`, a
banner above every page names it, with a Reconnect link.

Name it as `$oauth:<name>` wherever a `$cred:` header would go. The runtime
sends a fresh access token, refreshing it before it expires; one refresh runs
per credential, across replicas too, and the rotated refresh token is stored
before the new access token is sent. When an MCP server refuses the token
anyway (`401` with `error="invalid_token"`), the runtime refreshes it once and
retries the call once; a second refusal moves the credential to
`needs_reauth`. A credential that is not connected, or lost its grant
(`needs_reauth`), refuses the call. A field that takes a whole
`$cred:<name>` (`user_bearer`, `api_key_env`, an A2A peer's bearer, a signing
secret, a git `credential`) does not take `$oauth:`.

A snapshot carries an OAuth credential's config and `allowed_urls`, never its
grant: it restores as `needs_reauth`, and its owner connects it again.

### A client registered by hand — `registration: static` and the code flow

Google, Microsoft Entra ID and GitHub do not let a client register itself.
For them, `create` with `oauth.client: {"registration": "static",
"client_id": "<id>", "client_secret": "<secret>"}` and a required
`oauth.issuer`:

- `client_id` is shown by `get`/`list`. `client_secret` is write-only: sealed
  at create, masked in the transcript, never returned or snapshotted. It is
  required unless `token_endpoint_auth` is `none`; given a secret and no
  `token_endpoint_auth`, the client uses `client_secret_post`.
- The pinned issuer must be one the resource's metadata lists (a trailing `/`
  does not matter); the endpoints its own metadata names are then accepted on
  any https host (Google's token endpoint is on `oauth2.googleapis.com`).
- A static client never registers. `invalid_client` from the token endpoint
  moves it to `needs_reauth`: delete it and create it again.
- `client.flow` is `code` (the default for a static client) or `device` (the
  default for a dynamic one). `oauth_connect_start` takes `flow` for one
  connect. With `code`, a dynamic client registers the callback below as its
  redirect URI by itself.
- `oauth.authorize_params` adds only `access_type`, `prompt`,
  `include_granted_scopes`, `login_hint` and `hd` to the authorization URL.
  Google needs `{"access_type": "offline", "prompt": "consent"}` to return a
  refresh token.

The code flow returns the browser to
`<LOOMCYCLE_PUBLIC_URL>/v1/_oauth/credential/callback`; register that URL with
a static client (`get` shows it as `oauth.redirect_uri`). Without
`LOOMCYCLE_PUBLIC_URL` a code-flow connect is refused. `oauth_connect_start`
answers an `authorization_url` (one use, 10 minutes; a new start replaces
it). Open it in a browser signed in to the loomcycle Web UI as the person who
started the connect, approve, then confirm on the loomcycle page the provider
returns to. The grant is stored only when that page's same-origin POST
carries the starter's Web UI session, so a code-flow connect needs an
authenticated principal (refused in open mode). PKCE (S256) is always used;
no page shows the code, the state or a token.

A refused callback stores nothing and records `oauth_refused` with a reason:
`state_unknown`, `state_expired`, `authorization_refused`,
`session_mismatch` or `exchange_failed`; all but `state_unknown` also move the
credential to `needs_reauth` with that reason.

For a Google Doc sync, mount Google's server with
`Authorization: Bearer $oauth:<name>` and `X-Goog-User-Project: <project>`
(without the project header every call gets HTTP 403).

## Provider keys

A stored credential named for a provider env var (e.g. `ANTHROPIC_API_KEY`,
`BRAVE_API_KEY`) overrides the operator's host key for that run, so a tenant can
bring its own key and be billed for its own spend. A vendor key name applies
only to providers that talk to that vendor: a self-hosted endpoint the operator
declared on the same driver without naming a key takes no override and is
called with no key.

## Crypto keys held in an external KMS

A crypto key (usage `crypto`, for the Crypto tool) can reference a key held in
**Vault Transit, AWS KMS or Google Cloud KMS** instead of material stored here:
`create` with `usage: "crypto"`, `key_type`, `backend` (`vault`, `aws_kms` or
`gcp_kms`) and an `external` object. Only the reference is stored; every Crypto
operation on the key is a call to the KMS.

- `vault`: `address` (an https URL whose host is on the operator's host
  allowlist), `key` (the Transit key name), optional `mount` (default
  `transit`) and `namespace`, and `token`.
- `aws_kms`: `region`, `key_id` (a key id, key ARN, `alias/<name>` or alias
  ARN), `access_key_id`, `secret_access_key`, optional `session_token`.
- `gcp_kms`: `key` (`projects/<p>/locations/<l>/keyRings/<r>/cryptoKeys/<k>`,
  optionally `/cryptoKeyVersions/<n>` for any type but aes-256-gcm) and
  `service_account` (a service-account key JSON).

Each credential field is `$cred:<name>`: an ordinary credential stored in the
**same scope as the key** (a user key reads the user's, a tenant key the
tenant's), without `allowed_urls`. The KMS is asked at `create` that the key
exists, is enabled and is of `key_type` (ed25519 is Vault only; `ml-dsa-44`,
`-65` and `-87` work in all three; `mlkem768-x25519` is Google only, as a
`KEM_XWING` key; `mlkem768` and `mlkem1024` are AWS only, as an `ML_KEM_768` or
`ML_KEM_1024` key, and have no elliptic curve beside ML-KEM; `mlkem1024-p384`
works in none). Such a key is added outside a
run. Its versions live in the KMS: `rotate`,
`set_min_version`, `delete_version` and `export_key` refuse it, and `delete`
removes only the reference.

Changes to one key made at the same moment, on several replicas too, are
applied one after the other, so two rotations add two versions. An answer that
the credential is being changed by another request means: send it again.

## vs. per-run credentials

`CredentialDef` is the **durable** store. A trigger (schedule / webhook / A2A)
can also carry a **per-run** named-credentials map supplied at fire time — see
`help(topic="per-run-credentials")`. Prefer the durable store for anything
long-lived; use per-run for one-off or externally-injected secrets.

## Cross-references

- `help(topic="per-run-credentials")` — the per-run named-credentials map on triggers.
- `help(topic="operator-tokens")` — bearer tokens that authenticate a principal (distinct from stored secrets).
- `Context op=self` — the identity (tenant/user/agent) credentials resolve against.
