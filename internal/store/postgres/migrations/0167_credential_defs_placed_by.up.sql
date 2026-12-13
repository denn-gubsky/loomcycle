-- 0167_credential_defs_placed_by.up.sql — who placed a user's credential for
-- them (RFC ID part B).
--
-- An operator may place a credential in a named user's scope; the row records
-- the placer so the user sees it in their own list, and so a placement never
-- silently overwrites a credential the user wrote. '' = the user wrote it,
-- which every existing row did.
ALTER TABLE credential_defs ADD COLUMN IF NOT EXISTS placed_by TEXT NOT NULL DEFAULT '';
