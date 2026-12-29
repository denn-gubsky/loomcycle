-- 0197_def_code_author.up.sql — who stored the code a definition carries.
--
-- A code body runs in the server's own process, and since RFC JF only the
-- operator of the deployment may store a new one unless the operator opened
-- it. Bodies stored before that, or while it was open, keep running, so the
-- report the operator reads at start needs to say whose each one is.
--
--   ''                 — the version carries no code, or predates this column:
--                        not known, and the report says so. An agent's and a
--                        team's operator_authored still names an operator's.
--   admin              — the operator of the deployment.
--   tenant_operator    — a tenant's operator.
--   member             — a member of the tenant.
--   run                — an agent's run.
--   operator           — one of the first two: code carried over from a row
--                        that predates the column.
--
-- IF NOT EXISTS: the memory_embeddings repair test rewinds the version
-- pointer and replays every later migration.
ALTER TABLE agent_defs ADD COLUMN IF NOT EXISTS code_author_class TEXT NOT NULL DEFAULT '';
ALTER TABLE teamdefs   ADD COLUMN IF NOT EXISTS code_author_class TEXT NOT NULL DEFAULT '';
ALTER TABLE hook_defs  ADD COLUMN IF NOT EXISTS code_author_class TEXT NOT NULL DEFAULT '';
