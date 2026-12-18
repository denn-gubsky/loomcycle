-- 0179_token_usage_origin.up.sql — where a usage row's call came from (RFC IO
-- §5.1): 'app' for a call a workspace program made through its run (an
-- embedding, a rerank, a Decision; RFC IO Amendment 1 Q-B), '' for every
-- other call, the run's own model calls included, and for every row before
-- this migration. Nothing is backfilled.
--
-- The archive keeps it, so it joins the archive's primary key as the function
-- key (0163) did, and what a program spent does not fold into the run's own
-- calls once its rows pass the detail window. Every existing archive row
-- holds '', so the wider key admits them all.
--
-- Non-secret: a fixed label.
--
-- IF [NOT] EXISTS throughout: the memory_embeddings repair test rewinds the
-- version pointer and replays every later migration.
ALTER TABLE token_usage   ADD COLUMN IF NOT EXISTS origin TEXT NOT NULL DEFAULT '';
ALTER TABLE usage_archive ADD COLUMN IF NOT EXISTS origin TEXT NOT NULL DEFAULT '';
ALTER TABLE usage_archive DROP CONSTRAINT IF EXISTS usage_archive_pkey;
ALTER TABLE usage_archive ADD CONSTRAINT usage_archive_pkey
    PRIMARY KEY (period_start, tenant_id, user_id, provider, model, credential_source, purpose, tier, user_tier, function_key, origin);
