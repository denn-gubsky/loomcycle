---
name: Webhook/status
description: "Webhook op=status — how a delivery queued with op=send is doing: queued, delivered, failed or dead, with its attempts and the last answer."
---
`status` reads one delivery that your run, or a run of the same tree, queued
with `op=send`.

## Arguments

- `delivery_id` (required) — the id `send` returned.

## Returns

- `state` — `queued` (waiting or between attempts), `delivered`, `failed`
  (the endpoint refused it, or it can no longer be sent as defined) or `dead`
  (out of attempts or time).
- `attempts` — requests made so far.
- `last_status`, `last_error` — the last answer's HTTP status, and why the
  last attempt did not deliver.
- `next_attempt_at`, `gives_up_at` — while it is queued.
- `finished_at` — once it is not.

It never returns the body you sent or the endpoint's response: a queued
delivery keeps no response.

## Errors

- The id is not one of this run tree's deliveries. A delivery of another run
  tree, or of another tenant, reads as not found.

## Examples

```json
{"op": "status", "delivery_id": "whd_5f0c2a9e41b7d3a86c1e9f02"}
```

```json result
{"delivery_id": "whd_5f0c2a9e41b7d3a86c1e9f02", "name": "crm-alerts", "state": "delivered", "attempts": 2,
 "last_status": 200, "queued_at": "2026-12-10T18:04:11Z", "finished_at": "2026-12-10T18:04:43Z"}
```
