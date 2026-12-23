<!--
  This file is an MD-EXPORT of the loomcycle document store — the store is the
  source of truth (/loomcycle/docs/external-api). Re-export it after editing the
  store; do not hand-edit here as the primary copy.
-->
# loomcycle data API — external HTTP access

loomcycle publishes a machine-readable **OpenAPI 3.1** contract for its memory
and document/path storage, its decision-model routes and its crypto route, so
any application or language can generate a client instead of hand-rolling
requests. This guide is the entry point; the contract itself is authoritative.

## Where the contract lives

Every loomcycle instance serves these **unauthenticated** (the contract is
non-secret; the data behind it is bearer-gated):

- `GET /v1/openapi.yaml` — the spec, verbatim.
- `GET /v1/openapi.json` — the same spec rendered as JSON (for tools that
  prefer it).
- `GET /v1/docs` — a self-contained **Swagger UI** console (no CDN, works
  air-gapped). Use its **Authorize** button to paste a bearer, then "Try it
  out" against the live server.

## Authentication

All data routes require a bearer token minted by an `OperatorTokenDef`, carrying
an authoritative `(tenant, subject, scopes)`. The memory + document + path
families require the `substrate:tenant` scope and are also reachable by a
**non-isolated tenant member** (a `runs:*` / `channel:*` user token); an isolated
`substrate:user` token is confined and refused. The tenant is always derived
server-side from the token — never from the request. The `?scope_id=` /
`?tenant=` query params only re-focus a browse WITHIN the caller's authorized
tenant (an admin may cross tenants). Naming another subject is the operator's:
a member may name only itself, or a subject its access-control rules let it
`browse` (`document:user` / `memory:user` with `owner_is_self: false`), or an
agent it may run — and only to read there: a member's write to any scope but
its own user scope is refused, an agent's scope included (the Web UI's agent
memory and documents are read-only for a member). A member has no off-run agent
scope of its own: `scope=agent` without naming an agent is refused. A
`memory:user` browse grant reads the colleague's memory but not her documents'
text (chunk rows are left out, and searching her documents is refused) unless
`document:user` is granted too, and a maintenance pass (`project`, `reindex`,
`derive_units`, `describe_images`) runs on her scope only as a dry run.
Anything else is `404 not_found`.

## Generate a client

Point any OpenAPI generator at the served spec. For example, with
[`openapi-generator`](https://openapi-generator.tech):

```
openapi-generator generate \
  -i http://localhost:8787/v1/openapi.json \
  -g python \
  -o ./loomcycle-client
```

Swap `-g python` for `typescript-axios`, `go`, `java`, `rust`, etc. The
generated client covers the whole surface below.

## What's covered

- **Memory (REST):** list scopes / scope_ids / entries, get / put / delete an
  entry, read a key's previous value (`GET …/keys/{key}?previous=true`) or
  restore it (`POST /v1/_memory/scopes/{scope}/{scope_id}/restore/{key}`;
  RFC HW), semantic `search` (over KV entries **and** document-chunk bodies),
  `embed_stats`, and `reembed`.
- **Documents + Path (op-dispatch):** `POST /v1/_document` and `POST /v1/_path`
  each take a single request body discriminated on an `op` field — the request
  body mirrors the `Document` / `Path` tool input, and the response is the
  tool's own JSON result (shape varies by `op`). A tool refusal returns HTTP 422
  with `{code:"tool_refused", ...}`. This models the endpoints exactly as they
  behave (they forward the body to the tool verbatim). Restoring a deleted
  document is the `restore_document` op here, and `list_deleted` lists what
  can be restored (RFC HW).
- **Assets:** `GET /v1/_document/asset/{chunk_id}` returns a chunk's binary
  image.
- **Exports:** `GET /v1/_document/export/{document_id}?format=pdf|docx|odt|epub|html|md`
  returns a Document rendered as a file, as an attachment named after its
  title. It reads the document with the caller's own access (open to a
  tenant's members, like the other document routes), answers a missing or
  unreadable document with the same 404, and audits each download as
  `document_exported`. See
  [DOCUMENTS.md](documents/export-files.md#getting-a-file-out--pdf-word-html-markdown-rfc-gr).
- **Decision models:** `POST /v1/_decide` asks a decision model typed questions
  about state you supply, and `GET /v1/_decide/models` lists the models a call
  may name with their limits. Both need the `runs:create` scope, not
  `substrate:tenant`. See [DECISION-MODELS.md](DECISION-MODELS.md).
- **Calc:** `POST /v1/_calc` evaluates one expression with the `Calc` tool —
  exact arithmetic, statistics, finance, units and dates — outside a run. The
  body is the tool's input (`expr`, `vars`, `digits`, `seed`) and a 200 is its
  result. Any token may call it, a member or an isolated `substrate:user`
  included, except one limited to certain agents. A validation refusal is
  `400`, a business one (`domain`, `step_limit`, ...) `422`, each carrying the
  tool's error code, hint and category; `from` and `to` need a run and are
  refused. Each call takes one from the token's run rate (`429` past it). See
  [CALC.md](CALC.md).
- **Crypto (op-dispatch):** `POST /v1/_crypto` encrypts, decrypts, signs,
  verifies, MACs and makes one-time codes with keys the runtime holds; the body
  is the `Crypto` tool's input (plus an admin-only `tenant`), and key material is
  never returned. It needs `substrate:tenant` and, unlike the data routes, is
  **not** open to a tenant's members. Each call takes one from the token's run
  rate (`429` past it). See [CREDENTIALS.md](CREDENTIALS.md).

The contract does not describe the rest of the HTTP API (runs, usage, limits,
definitions, users).

An app that lets a person work in several tenants as a guest reads the list for
its picker from `GET /v1/_me/tenants` and enters one with `tenant=` on the
authorize request. Operators admit guests with `/v1/_users/guests`. Both are
described in [CONFIGURATION.md](CONFIGURATION.md), under **Guests** and
**Entering another tenant as a guest**, and typed in `@loomcycle/client`. So are
the invitations for a sign-in gate, `/v1/_users/invitations`
([Gate invitations](configuration/gate-invitations.md)).

## Notes for consumers

- The op-dispatch endpoints are intentionally not idiomatic REST — one path,
  many ops selected by `op`. A generated client exposes them as operations
  (`documentOp`, `pathOp`, `cryptoOp`) taking the discriminated body.
- `/v1/_memory/search` and the document/path endpoints require SQL Memory /
  vector support for some ops; unsupported requests return a `503` or a `400`
  with a diagnostic `code`.
- The spec is kept honest by drift tests that fail if a `Document` / `Path`
  tool op is added or removed without updating the contract, if the `Crypto`
  tool's fields or their values change without it, or if the decision request
  or a decision failure code changes without it.

## Change feed — react to changes instead of polling

When the change-data-capture feed is enabled (`LOOMCYCLE_MEMORY_CHANGES_ENABLED=1`), loomcycle emits a **value-free** change event on every memory/document write — the coordinate of *what* changed (`{seq, type, tenant, scope, scope_id, key|chunk_id, document_id, at}`), not the value. A document change names its `document_id` (absent when the writer could not say, and on rows written before the field existed); statement changes arrive as `document.edges.changed`, one per endpoint document. A consumer reads the current value via the data API above. Off by default: when off there is zero overhead and no table growth.

**Subscribe (pull, SSE).** `GET /v1/_memory/changes?since=<seq>` and `GET /v1/_document/changes?since=<seq>` stream events as they happen; `seq` is a monotonic cursor to resume from. `substrate:tenant` scope; each stream is your own tenant's changes only (not member-accessible — the feed is operator observability). A tenant member watches documents through `GET /v1/_document/feed?scope=user|tenant` instead: one scope, only documents the caller can list, no cursor (see [DOCUMENTS.md](documents/reader-feed.md#watching-documents-change--the-reader-feed-rfc-fv)).

Each stream carries three SSE event names; ignore any other name a newer server adds:

- `event: feed` — sent once, first: `{enabled, since, embedder}`. `enabled:false` means writes are not being captured (the stream would otherwise just idle); `since` is the cursor the server is actually using.
- `event: change` — one per change, the coordinate above.
- `event: error` — `{"code":"store_unavailable","error":"<short description>"}` when the server cannot read the change store. Sent once at the start of each failure streak, not on every retry; the stream stays open and keeps retrying with backoff (up to ~5 s between reads). The cursor does not move while reads fail, so nothing is skipped: when reads recover, `change` frames simply resume from where they stopped (there is no separate "recovered" frame, and `feed` is not re-sent). Without this frame a broken store would look exactly like a quiet one.

The `feed` and `error` payloads carry no `type` field; the SSE event name is the discriminator.

**Push (webhook).** Declare a `change_subscriptions:` entry in operator yaml and loomcycle POSTs signed batches to your callback:

```yaml
change_subscriptions:
  my-consumer:
    callback_url: "https://consumer.example/loomcycle-changes"
    secret_env: LOOMCYCLE_CHANGE_SUB_SECRET   # env NAME of the HMAC key (allowlisted)
    tenant_id: ""                             # which tenant's feed ("" = every tenant; each change names its own)
    kinds: [memory, document.chunk.updated]   # optional (scope, kinds) filter
    # allow_private_host: true                # to deliver to a private-network callback
```

A subscription naming a `tenant_id` delivers that tenant's changes only. One with no `tenant_id` is the operator's feed of **every** tenant (including the legacy `LOOMCYCLE_AUTH_TOKEN`'s `default`), each change naming its `tenant`; subscriptions exist only in operator yaml, so no tenant can declare one. Declare one subscription per tenant when each tenant's changes belong at a different endpoint.

Each POST carries `X-Loomcycle-Signature: hex(hmac-sha256(secret, body))` — verify it with the secret to authenticate the sender. Delivery is **at-least-once** (a persisted cursor resumes across restarts); dedupe on the `seq`.

**Environment flags:**

- `LOOMCYCLE_MEMORY_CHANGES_ENABLED=1` — turn the feed on.
- Change rows are kept 24 hours; push delivery reads the feed every 5 seconds.
- A principal holds at most 4 concurrent `GET /v1/_document/feed` streams on a replica.

## loomcycle → loomcycle, and the gRPC/Python twin

Two more ways to consume the same memory surface:

- **A peer as a memory backend.** A `kind: remote` memory backend proxies an agent's memory to *another* loomcycle instance's `/v1/_memory/*` — one loomcycle uses another's memory as a backend (the peer embeds server-side). See [MEMORY-BACKENDS.md](MEMORY-BACKENDS.md).
- **A peer document as a federated source (RFC CE).** Declare a peer under `document_sources:` (see `loomcycle.example.yaml`), then bind a local document to a peer document with `Document op=set_remote` (`source` + `remote_ref`) and reconcile its keyed chunks with `op=sync`. `direction:pull` (default) copies the peer's chunks in; `direction:push` writes this document's chunks up to the peer. Either way sync reconciles by `natural_key`, carrying each keyed chunk's **body, tags, hierarchy** (it lands under its keyed parent at its sibling position — a chunk whose parent isn't keyed re-homes to the root) and its **manual cross-reference links**. A new key is created — unless a chunk of another local document holds it, which is reported as a conflict (`conflicts` / `conflicting_keys`) and left alone; pulled links arrive as proposals for review unless the source declares `trust: asserted` (operator-only); a diverged body is updated in place (the overwritten body kept in the *losing side's* chunk history — the local document for pull, the peer for push); a chunk with no `natural_key` is excluded and counted; auto `[[name]]` links are regenerated from bodies on each side, so they aren't synced. `op=diff_remote` is the read-only dry-run: it aligns keyed chunks by `natural_key` and reports `only_local` / `only_remote` / `diverged` / `retagged` / `reparented` / `same` (plus the unkeyed and edge-drift counts) without touching either side, so you can see exactly what a pull or push would change first. Auth + SSRF mirror the remote memory backend (`api_key_env` is a credential-allowlisted env-var *name* resolved at use time, or `$cred:<name>` — a tenant-scope `CredentialDef` resolved in the tenant that owns the source, never the calling run's; the peer host is dialed through the SSRF guard — a yaml-declared source keeps its own host, while one authored at runtime needs a host the operator lists in `LOOMCYCLE_HTTP_HOST_ALLOWLIST` or `LOOMCYCLE_HTTP_PRIVATE_HOST_ALLOWLIST` — checked at authoring, restore and dial — may not name a private/metadata IP literal, and reaches a private host only when the operator lists that hostname in `LOOMCYCLE_HTTP_PRIVATE_HOST_ALLOWLIST`; only a `substrate:admin` may set its `api_key_env` to an env var name; anyone else uses no credential, a `$cred:<name>` that already exists at tenant level in their own tenant, or a `key_per_tenant` `env_pattern` with `{tenant_id}`). A source can be declared in `document_sources:` yaml **or authored at runtime** as a versioned, tenant-scoped `DocumentSourceDef` substrate — over HTTP (`POST /v1/_documentsourcedef`), MCP (`documentsourcedef`), gRPC (`DocumentSourceDef`), or the TS/Python adapters (`documentSourceDef` / `document_source_def`); `set_remote`/`sync` resolve a name against the tenant's substrate first, then static yaml, then the shared substrate.
- **gRPC / Python.** The memory surface is also a gRPC RPC (`Memory`), so the Python client reaches it the same way it reaches documents and paths: `await client.memory({"op": "get", "scope": "user", "key": "tone"})`. The TypeScript client uses the HTTP surface above.
