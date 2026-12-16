-- 0174_credential_defs_lend_to.up.sql — the child agents an agent-scope
-- credential is lent to (RFC IK).
--
-- A JSON array of agent names or `/`-globs: a child the credential's agent
-- starts, in a run with no user scope, and whose name it matches, may use the
-- credential. Metadata, never a secret. '' = lent to no one, which every
-- existing row is.
ALTER TABLE credential_defs ADD COLUMN IF NOT EXISTS lend_to TEXT NOT NULL DEFAULT '';
