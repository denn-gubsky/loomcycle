-- 0163_token_usage_function_key.up.sql — the caller's function key a usage
-- row was spent under (RFC HZ).
--
-- A caller names a piece of work (its cost-aggregation bucket) with
-- parent_context.function_key on the root run; sub-agents inherit it. The
-- ledger now records it on every row charged to such a run, so a usage report
-- can group and filter by it. '' is no key: a call charged to no run, a run
-- that set none, and every row from before this migration. Nothing is
-- backfilled.
--
-- The archive keeps the key, so it joins the archive's primary key as purpose
-- (0113) and the tiers (0125) did, and a project's cost does not shrink once
-- its rows pass the detail window. Every existing archive row holds '', so the
-- wider key admits them all.
--
-- The index serves a report filtered by one key in one tenant over a window.
--
-- Non-secret: a caller-set label, already stored on the run's row.
--
-- IF [NOT] EXISTS throughout: the memory_embeddings repair test rewinds the
-- version pointer and replays every later migration.
ALTER TABLE token_usage   ADD COLUMN IF NOT EXISTS function_key TEXT NOT NULL DEFAULT '';
ALTER TABLE usage_archive ADD COLUMN IF NOT EXISTS function_key TEXT NOT NULL DEFAULT '';
ALTER TABLE usage_archive DROP CONSTRAINT IF EXISTS usage_archive_pkey;
ALTER TABLE usage_archive ADD CONSTRAINT usage_archive_pkey
    PRIMARY KEY (period_start, tenant_id, user_id, provider, model, credential_source, purpose, tier, user_tier, function_key);
CREATE INDEX IF NOT EXISTS token_usage_tenant_function_key_ts ON token_usage (tenant_id, function_key, ts);
