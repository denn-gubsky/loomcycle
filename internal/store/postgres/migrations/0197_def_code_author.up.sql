-- 0197_def_code_author.up.sql — who stored the code a definition carries.
--
-- A code body runs in the server's own process, and since RFC JF only the
-- operator of the deployment may store a new one unless the operator opened
-- it. Bodies stored before that, or while it was open, keep running, so the
-- report the operator reads at start needs to say whose each one is.
--
--   ''                 — the version carries no code, or predates this column:
--                        not known, and the report says so, whatever the row's
--                        operator_authored: that may be the tenant's operator.
--   admin              — the operator of the deployment.
--   tenant_operator    — a tenant's operator.
--   member             — a member of the tenant.
--   run                — an agent's run.
--   unknown            — code carried over from a row that predates the column.
--
-- code_authoring_closed holds one row once this deployment has had more than
-- one principal, or a sign-in gate. The unset setting admits members only on an
-- installation of one; if it followed the count back down, a member could end
-- its own token and have a run that was waiting store code. Nothing deletes the
-- row: the operator reopens with LOOMCYCLE_CODEJS_AUTHORING.
--
-- IF NOT EXISTS: the memory_embeddings repair test rewinds the version
-- pointer and replays every later migration.
ALTER TABLE agent_defs ADD COLUMN IF NOT EXISTS code_author_class TEXT NOT NULL DEFAULT '';
ALTER TABLE teamdefs   ADD COLUMN IF NOT EXISTS code_author_class TEXT NOT NULL DEFAULT '';
ALTER TABLE hook_defs  ADD COLUMN IF NOT EXISTS code_author_class TEXT NOT NULL DEFAULT '';

CREATE TABLE IF NOT EXISTS code_authoring_closed (
    singleton INTEGER     PRIMARY KEY CHECK (singleton = 1),
    closed_at TIMESTAMPTZ NOT NULL
);
