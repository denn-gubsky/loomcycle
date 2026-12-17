-- 0178_cache_write_long_tokens.up.sql — RFC IL P1: the cache writes made
-- with the long TTL (Anthropic's 1h, OpenAI's 12h), which are priced higher
-- than the 5-minute write (pricing cache_write_long).
--
-- cache_creation_tokens stays the total of all cache writes; this column is
-- the long-TTL part of it, so a report can show the split and a re-price
-- can tell the two rates apart. 0 on every row before, which is what those
-- rows were: no driver read the TTL split until now.
--
-- On the ledger, its archive (summed per key like the other buckets) and the
-- run summary, which GET /v1/runs/{id} reads.
--
-- Non-secret: a count. Mirrors the SQLite columnsSection3.
--
-- IF NOT EXISTS: the memory_embeddings repair test rewinds the version pointer
-- and replays every later migration.
ALTER TABLE token_usage   ADD COLUMN IF NOT EXISTS cache_write_long_tokens BIGINT NOT NULL DEFAULT 0;
ALTER TABLE usage_archive ADD COLUMN IF NOT EXISTS cache_write_long_tokens BIGINT NOT NULL DEFAULT 0;
ALTER TABLE runs          ADD COLUMN IF NOT EXISTS cache_write_long_tokens BIGINT NOT NULL DEFAULT 0;
