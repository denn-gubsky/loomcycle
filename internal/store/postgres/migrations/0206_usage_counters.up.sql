-- 0206_usage_counters.up.sql — this month's tokens per (tenant, user, replica).
--
-- The ledger insert adds to the row of its replica in the same statement, so a
-- cluster's token budgets read a few counter rows a minute instead of adding up
-- the month's ledger. Replicas do not share a row, so none waits for another.
--
-- replica_id '' holds what the counters lacked when they were last compared
-- with the ledger: the calls from before this table, and those an older binary
-- records beside this one. Its row for tenant '' and user '' also says, in
-- updated_at, when that was. Rows older than last month are deleted then.
--
-- Half-empty pages keep the frequent updates on their page (HOT).
-- IF NOT EXISTS: the memory_embeddings repair test replays later migrations.
CREATE TABLE IF NOT EXISTS usage_counters (
    month      TIMESTAMPTZ NOT NULL,
    tenant_id  TEXT        NOT NULL,
    user_id    TEXT        NOT NULL,
    replica_id TEXT        NOT NULL,
    tokens     BIGINT      NOT NULL DEFAULT 0,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (month, tenant_id, user_id, replica_id)
) WITH (fillfactor = 50);
