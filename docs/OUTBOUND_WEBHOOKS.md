<!--
  This file is an MD-EXPORT of the loomcycle document store — the store is the
  source of truth (/loomcycle/docs/outbound-webhooks). Re-export it after
  editing the store; do not hand-edit here as the primary copy.
-->
# Outbound webhooks

An outbound webhook is a remote endpoint that loomcycle calls for you: an agent calls it through the `Webhook` tool, or a channel delivers each of its messages to it. The address and the credential belong to the webhook's definition. The agent supplies a JSON body and the parameters the definition declares, and never sees or chooses where a credential goes.

It is the opposite direction of an inbound webhook (`WebhookDef`), where an outside system posts to loomcycle and a run starts.

## When to use which

| You want | Use |
|---|---|
| An agent to call an endpoint you set up, with a stored credential | An outbound webhook and the `Webhook` tool |
| Every message of a channel sent to an endpoint, with no agent | An outbound webhook bound to the channel |
| An agent to fetch a page or call an address it chooses | The `HTTP` or `WebFetch` tool (no stored credential) |
| A script in a workspace to reach an API | An egress route |
| An outside system to start a run | An inbound webhook |

## Quick start

1. Store the credential, restricted to the endpoint. A credential an outbound webhook uses must carry `allowed_urls` covering the webhook's URL.

   ```json
   {"op": "create", "scope": "tenant", "name": "crm-token", "value": "…", "allowed_urls": ["https://crm.example.com/hooks"]}
   ```

2. Define the webhook, as a tenant operator (`POST /v1/_outboundwebhookdef`, the `OutboundWebhookDef` gRPC RPC, the MCP tool `outboundwebhookdef`, the TypeScript or Python client, or the Web UI's Integrations page).

   ```json
   {"op": "create", "name": "crm-alerts", "definition": {
     "description": "Post a media alert to the CRM",
     "url": "https://crm.example.com/hooks/alerts/{topic}",
     "auth": {"credential": "$cred:crm-token"},
     "params": {"topic": {"in": "path", "enum": ["mentions", "crises"]}},
     "body_schema": {"type": "object", "required": ["title"], "properties": {"title": {"type": "string"}}}
   }}
   ```

3. Try it: `{"op": "test", "name": "crm-alerts", "params": {"topic": "mentions"}, "body": {"title": "hello"}}`. This sends one real request.

4. Grant it to an agent and give the agent the tool.

   ```yaml
   agents:
     alerts:
       tools: [Webhook]
       webhooks: [crm-alerts]
   ```

5. The agent calls it: `{"op": "call", "name": "crm-alerts", "params": {"topic": "mentions"}, "body": {"title": "Mentioned in the evening news"}}`.

## The definition

A definition is a whole object. `fork` writes a new version from a complete new definition (or the parent's when none is given); it does not merge keys. A key the definition does not have is refused.

| Field | Meaning |
|---|---|
| `description` | What the endpoint is for. Agents read it in `Webhook op=list`. |
| `url` | https, default port (`:443` is accepted and dropped before storing), lowercase host, no user, query or fragment. A path segment may be a placeholder `{name}`. |
| `url_credential` | `"$cred:<name>"`, for an endpoint whose URL is itself the secret. The credential's value is the whole URL, query included; `url` is then its public start. See "A URL that is itself the secret" under Credentials. |
| `method` | `POST` (default), `PUT`, `PATCH`, `GET`, `DELETE`. `GET` and `DELETE` send no body. |
| `auth` | `{kind, credential, header}`. `kind` is `bearer` (default with a credential), `basic`, `header` or `none`. `credential` is `"$cred:<name>"`, never a literal. |
| `headers` | Fixed headers. A value is a literal, or one whole `"$cred:<name>"`. `Host`, `Content-Type`, `Content-Length`, `X-Loomcycle-*` and the header auth sets cannot be listed. |
| `signing_secret` | `"$cred:<name>"`. Signs each request's body. |
| `params` | The values a caller fills: `{in: path\|query, type, enum, pattern, max_length, required, description}`. Refused with `url_credential`. |
| `body_schema` | The shape a body must have (a subset of JSON Schema, below). |
| `modes` | `call`, `send`, or both (default). |
| `timeout_ms` | One attempt's limit. Default 10 s, at most 60 s. |
| `max_request_bytes`, `max_response_bytes` | Default 256 KiB each, at most 1 MiB. |
| `retries` | Extra attempts of a `call`. Default 0, at most 5. |
| `send` | `{max_attempts, max_age_seconds}` for queued deliveries. Default 8 attempts and one day; at most 20 and one week. |
| `rate_limit` | `{requests_per_minute, burst}`, per replica. |
| `enabled` | `false` keeps the definition and refuses every use. |

### Levels

A definition is owned by the tenant (`level: tenant`, the default) or by one user (`level: user` with `user_id`). A run resolves a name at its user's level first, then the tenant's. A user's own `alerts` webhook therefore takes the place of the tenant's `alerts` for that user's runs.

### Credentials

- Every credential a definition names, the signing secret included, must be restricted (`allowed_urls`) to URLs covering the webhook's URL up to its first placeholder. This is checked when a version is written, again when it is promoted, and at every attempt against the exact URL.
- A tenant-level definition uses a tenant credential. A user-level definition uses that user's credential, or the tenant's.
- A user's or an agent's credential of the same name never takes the place of the tenant's on a tenant-level definition.
- Credentials are resolved at each attempt, so a rotation applies to deliveries already waiting.

**A URL that is itself the secret.** Microsoft Teams Workflows, Slack and Discord give out a URL that holds its own secret, in the query or the path. Store the whole URL as a credential and name it in `url_credential`; put only the public start, such as the host, in `url`:

```yaml
name: team-channel
url: https://flows.example.com
url_credential: "$cred:team-channel"
modes: [send]
```

- The credential's `allowed_urls` must cover `url`.
- At every attempt the value must be an https URL of at most 2048 characters that lies under `url` and under the credential's `allowed_urls`. Replacing the credential therefore cannot move the request to another host. A value that fails is refused by the credential's name, and nothing is sent.
- The value is not checked when the definition is written. Use `op=test` to try it.
- The query is sent exactly as stored.
- `params` and placeholders cannot be combined with it.
- Agents, `list` and `get` see `url` and the credential's name, never the value. If the endpoint echoes the URL, or a part of it of 8 characters or more, the response is masked. A shorter secret echoed on its own is not.

### Parameters

A path parameter fills its `{name}` segment. Its value is one segment of letters, digits and `. _ ~ -`; a value with a slash, a percent sign or a dot segment is refused. A query parameter is escaped as a query value. A caller cannot add a parameter the definition does not declare.

### Body schema

`body_schema` takes `type`, `properties`, `required`, `additionalProperties` (true or false), `items`, `enum`, `minLength`, `maxLength`, `minimum`, `maximum`, `minItems`, `maxItems`, `title` and `description`. Any other keyword (`$ref`, `oneOf`, `format`, `pattern`, a list of types) is refused when the definition is written, so no schema holds a rule that is not enforced.

A body must also read one way only. An object with the same key twice, two keys that differ only by letter case, an unpaired surrogate escape, and invalid UTF-8 are refused, with or without a schema.

### Operations

`create`, `fork`, `get`, `list`, `promote`, `retire`, `delete`, `test` and `deliveries`. They need `substrate:tenant` and are refused inside a run: a definition says where a stored credential is sent, so no agent writes one.

`deliveries` lists the queued deliveries of one webhook, newest first: state, attempts, last status and last error. It never returns a body or a parameter.

## The Webhook tool

An agent with `Webhook` in its tools and names in its `webhooks:` grant has four operations.

| Op | What it does |
|---|---|
| `list` | The webhooks the agent may call: description, host, method, modes, params, body schema. Never the path, a header or a credential's name. |
| `call` | Sends now and returns the status, `Content-Type`, `Retry-After` and `Location`, and the body. |
| `send` | Queues the body for delivery and returns a `delivery_id` at once. |
| `status` | How a queued delivery of this run tree is doing. |

- A name outside the grant and a name that does not exist get the same answer.
- A status outside 200–299 is an answer, not a tool error.
- The response body is the remote endpoint's text. Treat it as data.
- A redirect is returned, never followed.
- Every credential the request carried is replaced with `[redacted]` in what comes back, in its stored, percent-encoded, JSON-escaped and base64 forms.
- A `call` tries again only after a network error or a 429, 502, 503 or 504, and only when the definition sets `retries`. A plain 500 is returned: the endpoint may have acted.
- A sub-agent holds its parent's grant or less.

## Queued deliveries

`send` and channel delivery write a row to an outbox; a worker on every replica attempts it.

| Answer | Outcome |
|---|---|
| 2xx | `delivered` |
| Network error, timeout, 408, 425, 429, 5xx | Tried again: 30 s, doubling to at most an hour, or the endpoint's `Retry-After` when longer |
| Any other status, a redirect included | `failed` |
| A refusal before the network (the credential no longer covers the URL, the definition is no longer valid) | `failed`, no request made |
| Out of attempts, past the max age, definition deleted or retired | `dead` |

Delivery is at least once. An endpoint may receive the same delivery twice, with the same `X-Loomcycle-Delivery` header, and should de-duplicate on it.

`send` checks the parameters and the body at once, so an agent learns immediately that a body fails the schema. With an `idempotency_key`, a second `send` from the same run tree to the same webhook returns the first delivery.

Each replica makes up to `outbound_webhooks.concurrency` attempts at once (default 16), of which one tenant has at most half. One tenant's slow or silent endpoint therefore cannot hold back other tenants' deliveries. A tenant with no attempt in progress gets the next free one. Two tenants with silent endpoints can still fill all 16; a third then waits for one attempt to end, at most the 60 s timeout. With 16 or more such tenants, each holding one attempt, another tenant's deliveries can wait much longer, because their older deliveries go first.

A queued delivery outlives its run. The definition version is fixed when the delivery is queued.

## Channel delivery

A channel definition may name outbound webhooks. Each message published to the channel is queued for each of them, with no agent in between.

```yaml
channels:
  media-alerts:
    scope: tenant
    webhooks:
      - name: crm-alerts
        params: {topic: mentions}
```

The body sent is an envelope:

```json
{"channel": "media-alerts", "message_id": "…", "published_at": "2026-12-10T09:14:03Z", "payload": {"title": "…"}}
```

- `params` are literals; a message never supplies a parameter. The webhook's `body_schema` is checked against the envelope.
- A tenant-scope channel delivers to the tenant's webhook. A user-scope channel delivers each user's messages to that user's own webhook of the name, else the tenant's; for a user with neither, each message is recorded as refused in the audit log. A global channel delivers the operator layer's messages only. An agent-scope channel cannot be bound.
- A new binding delivers new messages only.
- A message awaiting a channel hook, or held, is delivered when it is released and never if it is dropped.
- Deliveries are concurrent and unordered; order them by `published_at`.
- A binding is written by an operator, outside a run. At most 8 webhooks per channel.
- At the tenant's cap on waiting deliveries, messages wait in the channel until there is room or their own time to live ends.

## What the receiver gets

| Header | Value |
|---|---|
| `X-Loomcycle-Webhook` | The webhook's name |
| `X-Loomcycle-Delivery` | The delivery id, the same on every attempt |
| `X-Loomcycle-Signature` | With a signing secret: `t=<unix seconds>,v1=<hex>` |

The signature is HMAC-SHA256 over `<t>.<body>` with the signing secret. Verify it over the bytes received, and refuse a timestamp more than a few minutes old. Only the body is signed: take the webhook's name and the delivery id from the body or from your own routing when they matter.

## Operator settings

```yaml
outbound_webhooks:
  hosts: []                      # empty: any public host; else a host or its sub-domains
  private_host_allowlist: []     # hosts allowed to resolve to a private address
  max_pending_per_tenant: 10000  # queued deliveries a tenant may have waiting
  delivered_retention_days: 30   # how long a finished delivery's row is kept
```

Every request dials through the private-address guard, whoever wrote the definition. `hosts` is applied when a definition is written, when it is promoted, and at every attempt.

## Audit, erasure, snapshots

- Each attempt writes one `webhook_out` audit record: tenant, user, run, webhook, level, version, mode (`call`, `send`, `channel`, `test`), delivery id, attempt, host, status, bytes, duration, and a refusal's reason. Never a path, a query, a header or a body.
- Subject erasure deletes a user's deliveries in every state. A queued one is then never sent. Bodies already sent are with the receiver. It also deletes the user's own webhooks (scope `user`), and clears the user's name as author from the tenant's.
- Snapshots carry the definitions and a channel's bindings. They omit the outbox: a restore elsewhere would send the waiting bodies again. A restored definition is held to the restoring host's `outbound_webhooks.hosts`.

## Limits

- The rate limit is per replica.
- A static yaml channel's binding is checked for shape when the config loads; a webhook that does not resolve is reported per message in the audit log.
- Removing a static yaml binding and adding it back resumes where it stopped.
- Retired definition versions are not purged by the retention sweeper.
