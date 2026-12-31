# 9s. Outbound webhooks (`outbound_webhooks:`)

[All configuration pages](../CONFIGURATION.md)

Limits on the endpoints that agents and channels may send to through an `OutboundWebhookDef`. The definitions themselves are runtime data, written by a tenant operator; there is no yaml form of one.

```yaml
outbound_webhooks:
  hosts: []                      # empty: any public host; else a host or its sub-domains
  private_host_allowlist: []     # hosts allowed to resolve to a private address
  max_pending_per_tenant: 10000  # queued deliveries a tenant may have waiting
  delivered_retention_days: 30   # how long a finished delivery's row is kept
  concurrency: 16                # deliveries a replica attempts at once; one tenant has at most half
```

Every request dials through the private-address guard, whoever wrote the definition. `hosts` is applied when a definition is written, when it is promoted, and at every attempt.

Two other settings use these definitions: an agent's `webhooks:` list grants it names to call with the `Webhook` tool, and a tenant-, user- or global-scope channel's `webhooks:` list delivers each new message to them. Both are in [Outbound webhooks](../OUTBOUND_WEBHOOKS.md).
