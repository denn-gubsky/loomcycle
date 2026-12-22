-- 0184_generated_media.down.sql — drop the generated media columns. The count
-- of pieces and the record of what generated each file are lost.
ALTER TABLE file_provenance DROP COLUMN IF EXISTS generated_by;
ALTER TABLE file_provenance DROP COLUMN IF EXISTS generated_input;
ALTER TABLE file_provenance DROP COLUMN IF EXISTS generated;
ALTER TABLE usage_archive   DROP COLUMN IF EXISTS pieces;
ALTER TABLE token_usage     DROP COLUMN IF EXISTS pieces;
