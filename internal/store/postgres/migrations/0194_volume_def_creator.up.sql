-- 0194_volume_def_creator.up.sql — who created a persistent volume.
--
-- A tenant member may create a volume, and purging one deletes its files. The
-- row did not say whose it is, so any member could delete a colleague's. A
-- volume has no versions and no active pointer, so its creator is recorded on
-- the row itself, in the form 0150 and 0193 gave the promoter of the other
-- families: the authz.SubjectRef JSON (ids only, never a bearer) and the class.
--
--   creator_class NULL      — created before this migration: unknown, so only
--                             an operator may change, delete or purge it.
--   class set, subject ''   — recorded; nobody was on the create's ctx.
--   class set, subject JSON — the creator.
-- NULLABLE with no DEFAULT on purpose: a default would make every existing
-- volume read as recorded.
--
-- IF NOT EXISTS: the memory_embeddings repair test rewinds the version
-- pointer and replays every later migration.
ALTER TABLE volume_defs ADD COLUMN IF NOT EXISTS creator_subject TEXT;
ALTER TABLE volume_defs ADD COLUMN IF NOT EXISTS creator_class   TEXT;

-- A delete leaves the volume's files on disk, so it must not leave them to
-- whoever takes the name next: the creator of a deleted volume is kept here
-- until a volume is created there again. A table of its own, not a mark on
-- volume_defs, so a replica still on the previous release does not read a
-- deleted volume as a live one.
CREATE TABLE IF NOT EXISTS volume_def_leftovers (
    tenant_id       TEXT NOT NULL DEFAULT '',
    name            TEXT NOT NULL,
    creator_subject TEXT,
    creator_class   TEXT,
    PRIMARY KEY (tenant_id, name)
);
