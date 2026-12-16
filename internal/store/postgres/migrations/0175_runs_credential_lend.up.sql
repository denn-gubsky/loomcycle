-- 0175_runs_credential_lend.up.sql — the credentials a sub-run was lent by
-- its parent when it started (RFC IK).
--
-- A JSON object {parent, child, names}: the parent's agent name, the child's,
-- and the names of the parent's agent-scope credentials whose lend_to named
-- the child at its start. Names only, never a value. Resume and restore
-- rebuild a run's identity from its row, so the record rides the row like
-- credentials_no_user_scope. '' = nothing lent, which every existing row is.
ALTER TABLE runs ADD COLUMN IF NOT EXISTS credential_lend TEXT NOT NULL DEFAULT '';
