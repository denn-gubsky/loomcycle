-- 0150_def_active_promoter.down.sql — drop the promoter record (RFC HP §2).
ALTER TABLE teamdef_active        DROP COLUMN IF EXISTS promoter_class;
ALTER TABLE mcp_server_def_active DROP COLUMN IF EXISTS promoter_class;
ALTER TABLE mcp_server_def_active DROP COLUMN IF EXISTS promoter_subject;
ALTER TABLE hook_def_active       DROP COLUMN IF EXISTS promoter_class;
ALTER TABLE hook_def_active       DROP COLUMN IF EXISTS promoter_subject;
ALTER TABLE skill_def_active      DROP COLUMN IF EXISTS promoter_class;
ALTER TABLE skill_def_active      DROP COLUMN IF EXISTS promoter_subject;
ALTER TABLE agent_def_active      DROP COLUMN IF EXISTS promoter_class;
ALTER TABLE agent_def_active      DROP COLUMN IF EXISTS promoter_subject;
