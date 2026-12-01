-- 0150_def_active_promoter.up.sql — RFC HP §2: who made a definition's
-- active version active.
--
-- A definition's active version is what every run of its name in the tenant
-- gets, and a tenant member can promote one. The member activation guard
-- (RFC HP P2) asks whose version a name's pointer holds, so each pointer of
-- the agent, skill, hook and MCP server families records its promoter: the
-- authz.SubjectRef JSON (ids only, never a bearer) and the class
-- ('operator' or 'member'). The team pointer already records the subject
-- (promoter_acl_owner, 0121) and gains only the class.
--
-- Three states, written and read through sqlshared (def_promoter.go):
--   promoter_class NULL     — promoted before this migration: the holder is
--                             unknown, never "nobody" (RFC HP D1).
--   class set, subject ''   — recorded; nobody was on the promote's ctx
--                             (teamdef_active: promoter_acl_owner '').
--   class set, subject JSON — the promoter.
-- NULLABLE with no DEFAULT on purpose: a default would make every existing
-- pointer read as recorded, erasing the difference.
--
-- TEXT, not JSONB: the value is opaque to SQL and the sqlite twin stores
-- TEXT. IF NOT EXISTS: the memory_embeddings repair test rewinds the version
-- pointer and replays every later migration.
ALTER TABLE agent_def_active      ADD COLUMN IF NOT EXISTS promoter_subject TEXT;
ALTER TABLE agent_def_active      ADD COLUMN IF NOT EXISTS promoter_class   TEXT;
ALTER TABLE skill_def_active      ADD COLUMN IF NOT EXISTS promoter_subject TEXT;
ALTER TABLE skill_def_active      ADD COLUMN IF NOT EXISTS promoter_class   TEXT;
ALTER TABLE hook_def_active       ADD COLUMN IF NOT EXISTS promoter_subject TEXT;
ALTER TABLE hook_def_active       ADD COLUMN IF NOT EXISTS promoter_class   TEXT;
ALTER TABLE mcp_server_def_active ADD COLUMN IF NOT EXISTS promoter_subject TEXT;
ALTER TABLE mcp_server_def_active ADD COLUMN IF NOT EXISTS promoter_class   TEXT;
ALTER TABLE teamdef_active        ADD COLUMN IF NOT EXISTS promoter_class   TEXT;
