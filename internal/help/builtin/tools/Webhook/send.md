---
name: Webhook/send
description: "Webhook op=send — queue a JSON body for delivery to an outbound webhook and return at once; it is delivered in the background, retried while the endpoint is down, and outlives your run."
---
`send` hands a body to the runtime to deliver. You get a `delivery_id` back at
once; the request itself is made in the background, and made again if the
endpoint is down or busy, until it is delivered or the webhook's limits are
reached.

Use `send` when you only need the message to arrive: an alert, a notification,
a record for another system. Use `call` when you need the endpoint's answer.

## Arguments

- `name` (required) — a webhook from `op=list` whose `modes` include `send`.
- `params`, `body` — as for `call`. They are checked now: a missing
  parameter or a body that does not meet the schema is refused here, not
  found later in a failed delivery.
- `idempotency_key` — a key of your choosing, up to 128 characters. A second
  `send` with the same key to the same webhook, from this run or any run of
  its tree, queues nothing and returns the first delivery (`queued_now` is
  false). Set it when a step of yours might run twice.

## Returns

`{delivery_id, name, state: "queued", attempts: 0, queued_at, next_attempt_at,
gives_up_at, queued_now}`.

The delivery does not need your run: it goes on after you finish. Read how it
ended with `op=status` if you are still there to care.

## What "delivered" means

- A 2xx answer ends the delivery as `delivered`.
- A network error, a timeout, or a 408, 425, 429 or 5xx answer is tried again
  later, with a growing wait.
- Any other answer (a 4xx, a redirect) ends it as `failed`: the same body
  would be refused again.
- Out of attempts, or past the webhook's max age, it ends as `dead`.

Delivery is at least once: an endpoint may receive the same delivery twice,
with the same `X-Loomcycle-Delivery` header both times.

## Errors

As for `call` before the request is made, and: the webhook does not allow
`send`; too many deliveries are already waiting for your tenant.

## Examples

```json
{"op": "send", "name": "crm-alerts", "params": {"topic": "mentions"}, "body": {"title": "Mentioned in the evening news"}, "idempotency_key": "evening-news-2026-12-10"}
```

```json result
{"delivery_id": "whd_5f0c2a9e41b7d3a86c1e9f02", "name": "crm-alerts", "state": "queued", "attempts": 0,
 "queued_at": "2026-12-10T18:04:11Z", "next_attempt_at": "2026-12-10T18:04:11Z",
 "gives_up_at": "2026-12-11T18:04:11Z", "queued_now": true}
```
