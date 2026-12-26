# The `Webhook` tool — calling an endpoint with a stored credential

[Tools and tool policy](../TOOLS.md)

`Webhook` sends a JSON body to a remote endpoint an operator defined. The definition (`OutboundWebhookDef`) holds the address and the credential; the agent supplies the body and the declared parameters, and never sees or chooses where a credential goes.

It needs two things on the agent: `Webhook` in `tools:` and the webhook names in the `webhooks:` grant. A sub-agent holds its parent's grant or less.

| Op | What it does |
|---|---|
| `list` | The webhooks the agent may call: description, host, method, modes, params, body schema. Never the path, a header or a credential's name. |
| `call` | Sends now and returns the status, `Content-Type`, `Retry-After` and `Location`, and the body. |
| `send` | Queues the body for delivery and returns a `delivery_id` at once. |
| `status` | How a queued delivery of this run tree is doing. |

`OutboundWebhookDef` is refused inside a run, so no agent writes one. For an address the agent chooses, with no stored credential, use `HTTP` or `WebFetch`.

The full description is [Outbound webhooks](../OUTBOUND_WEBHOOKS.md); an agent reads the `Webhook` help topic.
