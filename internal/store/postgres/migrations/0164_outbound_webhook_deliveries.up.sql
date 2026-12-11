-- 0164_outbound_webhook_deliveries.up.sql — RFC HX P3: the outbox of outbound
-- webhook sends. An agent's Webhook op=send (or a channel bound to a webhook)
-- queues a row; a worker leases due rows, attempts each, and settles the
-- outcome with a compare-and-set on its lease_token. At least once: a worker
-- that dies mid-attempt holds only a lease, which lapses.
--
-- No credential column: the definition (def_id, the version fixed at
-- enqueue) names its credentials by reference, and they are resolved again at
-- every attempt.
-- params and body are TEXT, not JSONB: body is the exact bytes to send, and
-- JSONB would rewrite them. The caller has already checked them to be valid
-- UTF-8 JSON.
-- lease_until and finished_at hold the unix epoch for "none" (no lease, not
-- finished), so the claim compares lease_until <= now with no NULL branch.

CREATE TABLE IF NOT EXISTS outbound_webhook_deliveries (
    delivery_id     TEXT        PRIMARY KEY,
    tenant_id       TEXT        NOT NULL DEFAULT '',
    user_id         TEXT        NOT NULL DEFAULT '',
    run_id          TEXT        NOT NULL DEFAULT '',
    root_run_id     TEXT        NOT NULL DEFAULT '',
    name            TEXT        NOT NULL,
    scope           TEXT        NOT NULL DEFAULT 'tenant',
    scope_id        TEXT        NOT NULL DEFAULT '',
    def_id          TEXT        NOT NULL,
    mode            TEXT        NOT NULL,
    params          TEXT        NOT NULL DEFAULT '',
    body            TEXT        NOT NULL DEFAULT '',
    state           TEXT        NOT NULL DEFAULT 'queued',
    attempts        INTEGER     NOT NULL DEFAULT 0,
    max_attempts    INTEGER     NOT NULL,
    next_attempt_at TIMESTAMPTZ NOT NULL,
    expires_at      TIMESTAMPTZ NOT NULL,
    lease_token     TEXT        NOT NULL DEFAULT '',
    lease_until     TIMESTAMPTZ NOT NULL DEFAULT 'epoch',
    last_status     INTEGER     NOT NULL DEFAULT 0,
    last_error      TEXT        NOT NULL DEFAULT '',
    created_at      TIMESTAMPTZ NOT NULL,
    finished_at     TIMESTAMPTZ NOT NULL DEFAULT 'epoch',
    idempotency_key TEXT        NOT NULL DEFAULT ''
);

-- The worker's claim: due queued rows, oldest first.
CREATE INDEX IF NOT EXISTS outbound_webhook_deliveries_claim
    ON outbound_webhook_deliveries (state, next_attempt_at);
-- A webhook's listing, newest first.
CREATE INDEX IF NOT EXISTS outbound_webhook_deliveries_by_webhook
    ON outbound_webhook_deliveries (tenant_id, scope, scope_id, name, created_at);
-- One delivery per idempotency key within one run tree and webhook.
CREATE UNIQUE INDEX IF NOT EXISTS outbound_webhook_deliveries_idempotency
    ON outbound_webhook_deliveries (tenant_id, root_run_id, name, idempotency_key)
    WHERE idempotency_key <> '';
-- Subject erasure.
CREATE INDEX IF NOT EXISTS outbound_webhook_deliveries_by_user
    ON outbound_webhook_deliveries (tenant_id, user_id);
