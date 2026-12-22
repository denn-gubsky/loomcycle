-- 0184_generated_media.up.sql — what a media generation call made, and what
-- generated a file (RFC IT).
--
-- pieces is the pictures, sounds or songs one call made, the unit a per-piece
-- price is computed from. It is 0 on every other row and nothing is
-- backfilled. The archive sums it per key, as input_chars; the key does not
-- change, since purpose is already in it.
--
-- file_provenance.generated is the facts of a generated file as JSON (profile,
-- model, seed, licence, cost); generated_input is what the person asked for
-- (the prompt, the hashes of the pictures sent along) and generated_by who
-- asked, kept apart so a subject erasure clears them and leaves the facts. A
-- copy another person's run makes keeps generated_by, so it is reached too.
-- All '' on a file nothing generated.
--
-- IF NOT EXISTS: the memory_embeddings repair test rewinds the version pointer
-- and replays every later migration.
ALTER TABLE token_usage     ADD COLUMN IF NOT EXISTS pieces BIGINT NOT NULL DEFAULT 0;
ALTER TABLE usage_archive   ADD COLUMN IF NOT EXISTS pieces BIGINT NOT NULL DEFAULT 0;
ALTER TABLE file_provenance ADD COLUMN IF NOT EXISTS generated TEXT NOT NULL DEFAULT '';
ALTER TABLE file_provenance ADD COLUMN IF NOT EXISTS generated_input TEXT NOT NULL DEFAULT '';
ALTER TABLE file_provenance ADD COLUMN IF NOT EXISTS generated_by TEXT NOT NULL DEFAULT '';
