DROP TABLE IF EXISTS code_authoring_closed;
ALTER TABLE hook_defs  DROP COLUMN IF EXISTS code_author_class;
ALTER TABLE teamdefs   DROP COLUMN IF EXISTS code_author_class;
ALTER TABLE agent_defs DROP COLUMN IF EXISTS code_author_class;
