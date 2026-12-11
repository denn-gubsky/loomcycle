---
name: Webhook/list
description: "Webhook op=list — the outbound webhooks you may call, each with what it is for, where it goes by host, the params it takes and the body it expects."
---
`list` returns the webhooks your agent was granted. Call it before `call`:
it tells you which names exist for you and how to fill each call.

## Arguments

None besides `op`.

## Returns

`{webhooks: [...]}`, by name. Each entry:

- `name` — what you pass to `call`.
- `available` — false when the webhook is granted but not defined, retired or
  disabled by its operator; `reason` says which. A call to it is refused.
- `description` — what the endpoint is for, in its operator's words.
- `host` — where the body goes. Say this when you tell a person where you
  sent something.
- `method` — `POST` unless the operator chose another. `GET` and `DELETE`
  take no body.
- `modes` — how the webhook may be used. `call` must be among them for
  `op=call`.
- `level` — `tenant` (shared by your tenant) or `user` (the person you work
  for defined it; it takes the place of a tenant webhook of the same name).
- `params` — the values you supply, by name: `in` (`path` or `query`),
  `type`, `required`, and where set the `enum` of allowed values or the
  `pattern` a value must match.
- `body_schema` — when present, the shape your body must have.

An agent granted no webhooks gets an empty list.

## Examples

```json
{"op": "list"}
```

```json result
{"webhooks": [{"name": "crm-alerts", "available": true, "level": "tenant", "host": "crm.example.com", "method": "POST",
  "modes": ["call", "send"], "description": "Post a media alert to the CRM",
  "params": {"topic": {"in": "path", "type": "string", "required": true, "enum": ["mentions", "crises"]}},
  "body_schema": {"type": "object", "required": ["title"], "properties": {"title": {"type": "string"}}}}]}
```
