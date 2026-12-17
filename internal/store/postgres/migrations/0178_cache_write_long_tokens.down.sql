ALTER TABLE runs          DROP COLUMN IF EXISTS cache_write_long_tokens;
ALTER TABLE usage_archive DROP COLUMN IF EXISTS cache_write_long_tokens;
ALTER TABLE token_usage   DROP COLUMN IF EXISTS cache_write_long_tokens;
