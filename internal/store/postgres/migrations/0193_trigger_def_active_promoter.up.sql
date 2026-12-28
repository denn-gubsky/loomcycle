-- 0193_trigger_def_active_promoter.up.sql — who made a definition's active
-- version active, for the families 0150 left out.
--
-- A tenant member may write a schedule, a webhook, an A2A peer, an A2A server
-- card, a memory backend and a document source, and the active version is what
-- the whole tenant gets. The member promote guard (RFC HP) needs to know whose
-- version a name's pointer holds, so these pointers record their promoter as
-- the agent, skill, hook and MCP server ones do since 0150: the
-- authz.SubjectRef JSON (ids only, never a bearer) and the class.
--
-- The same three states, written and read through sqlshared (def_promoter.go):
--   promoter_class NULL     — promoted before this migration: the holder is
--                             unknown, never "nobody" (RFC HP D1).
--   class set, subject ''   — recorded; nobody was on the promote's ctx.
--   class set, subject JSON — the promoter.
-- NULLABLE with no DEFAULT on purpose: a default would make every existing
-- pointer read as recorded.
--
-- A schedule and a webhook already store their author (acl_owner, an
-- authz.SubjectRef with the author's token class), so an existing pointer of
-- those two takes its active version's author as its holder. The class says
-- operator for an admin's or a tenant operator's token and member for every
-- other: a member-held name is its own subject's to change and no other
-- member's, so a class this does not know never lets another member in. It is
-- who WROTE the version, not who promoted it; a version written inside a run
-- reads as the member's, which a later run may not replace. A row with no
-- readable author, and the other four families, stay unknown, so only an
-- operator may replace or retire them.
--
-- IF NOT EXISTS: the memory_embeddings repair test rewinds the version
-- pointer and replays every later migration.
ALTER TABLE schedule_def_active        ADD COLUMN IF NOT EXISTS promoter_subject TEXT;
ALTER TABLE schedule_def_active        ADD COLUMN IF NOT EXISTS promoter_class   TEXT;
ALTER TABLE webhook_def_active         ADD COLUMN IF NOT EXISTS promoter_subject TEXT;
ALTER TABLE webhook_def_active         ADD COLUMN IF NOT EXISTS promoter_class   TEXT;
ALTER TABLE a2a_agent_def_active       ADD COLUMN IF NOT EXISTS promoter_subject TEXT;
ALTER TABLE a2a_agent_def_active       ADD COLUMN IF NOT EXISTS promoter_class   TEXT;
ALTER TABLE a2a_server_card_def_active ADD COLUMN IF NOT EXISTS promoter_subject TEXT;
ALTER TABLE a2a_server_card_def_active ADD COLUMN IF NOT EXISTS promoter_class   TEXT;
ALTER TABLE memory_backend_def_active  ADD COLUMN IF NOT EXISTS promoter_subject TEXT;
ALTER TABLE memory_backend_def_active  ADD COLUMN IF NOT EXISTS promoter_class   TEXT;
ALTER TABLE document_source_def_active ADD COLUMN IF NOT EXISTS promoter_subject TEXT;
ALTER TABLE document_source_def_active ADD COLUMN IF NOT EXISTS promoter_class   TEXT;

UPDATE schedule_def_active a
   SET promoter_subject = (d.definition -> 'acl_owner')::text,
       promoter_class   = CASE WHEN split_part(d.definition -> 'acl_owner' ->> 'class', '+', 1) IN ('admin', 'tenant')
                               THEN 'operator' ELSE 'member' END
  FROM schedule_defs d
 WHERE d.def_id = a.def_id
   AND a.promoter_class IS NULL
   AND jsonb_typeof(d.definition -> 'acl_owner') = 'object'
   AND jsonb_typeof(d.definition -> 'acl_owner' -> 'tenant_id') = 'string'
   AND jsonb_typeof(d.definition -> 'acl_owner' -> 'subject') = 'string'
   AND jsonb_typeof(d.definition -> 'acl_owner' -> 'class') = 'string'
   AND d.definition -> 'acl_owner' ->> 'subject' <> ''
   AND d.definition -> 'acl_owner' ->> 'class' <> '';

UPDATE webhook_def_active a
   SET promoter_subject = (d.definition -> 'acl_owner')::text,
       promoter_class   = CASE WHEN split_part(d.definition -> 'acl_owner' ->> 'class', '+', 1) IN ('admin', 'tenant')
                               THEN 'operator' ELSE 'member' END
  FROM webhook_defs d
 WHERE d.def_id = a.def_id
   AND a.promoter_class IS NULL
   AND jsonb_typeof(d.definition -> 'acl_owner') = 'object'
   AND jsonb_typeof(d.definition -> 'acl_owner' -> 'tenant_id') = 'string'
   AND jsonb_typeof(d.definition -> 'acl_owner' -> 'subject') = 'string'
   AND jsonb_typeof(d.definition -> 'acl_owner' -> 'class') = 'string'
   AND d.definition -> 'acl_owner' ->> 'subject' <> ''
   AND d.definition -> 'acl_owner' ->> 'class' <> '';
