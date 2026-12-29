-- 0193_trigger_def_active_promoter.down.sql — drop the promoter record.
ALTER TABLE document_source_def_active DROP COLUMN IF EXISTS promoter_class;
ALTER TABLE document_source_def_active DROP COLUMN IF EXISTS promoter_subject;
ALTER TABLE memory_backend_def_active DROP COLUMN IF EXISTS promoter_class;
ALTER TABLE memory_backend_def_active DROP COLUMN IF EXISTS promoter_subject;
ALTER TABLE a2a_server_card_def_active DROP COLUMN IF EXISTS promoter_class;
ALTER TABLE a2a_server_card_def_active DROP COLUMN IF EXISTS promoter_subject;
ALTER TABLE a2a_agent_def_active DROP COLUMN IF EXISTS promoter_class;
ALTER TABLE a2a_agent_def_active DROP COLUMN IF EXISTS promoter_subject;
ALTER TABLE webhook_def_active DROP COLUMN IF EXISTS promoter_class;
ALTER TABLE webhook_def_active DROP COLUMN IF EXISTS promoter_subject;
ALTER TABLE schedule_def_active DROP COLUMN IF EXISTS promoter_class;
ALTER TABLE schedule_def_active DROP COLUMN IF EXISTS promoter_subject;
