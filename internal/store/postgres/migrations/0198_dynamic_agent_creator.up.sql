-- 0198_dynamic_agent_creator.up.sql — who registered an agent.
--
-- register_agent and unregister_agent checked only the tenant, so any member
-- could remove or replace an operator's registration, and then make a version
-- of its own active under the name. The registration now records who made it,
-- in the form 0194 gave the creator of a volume: the authz.SubjectRef JSON (ids
-- only, never a bearer) and the class.
--
--   creator_class NULL      — registered before this migration: unknown, so
--                             only an operator may remove or replace it.
--   class set, subject ''   — recorded; nobody was on the call's ctx.
--   class set, subject JSON — who registered it.
-- NULLABLE with no DEFAULT on purpose: a default would make every existing
-- registration read as recorded.
--
-- IF NOT EXISTS: the memory_embeddings repair test rewinds the version
-- pointer and replays every later migration.
ALTER TABLE dynamic_agents ADD COLUMN IF NOT EXISTS creator_subject TEXT;
ALTER TABLE dynamic_agents ADD COLUMN IF NOT EXISTS creator_class   TEXT;
