DROP TABLE IF EXISTS volume_def_leftovers;
ALTER TABLE volume_defs DROP COLUMN IF EXISTS creator_class;
ALTER TABLE volume_defs DROP COLUMN IF EXISTS creator_subject;
