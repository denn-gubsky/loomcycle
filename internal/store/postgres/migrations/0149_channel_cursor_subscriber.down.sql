-- 0149_channel_cursor_subscriber.down.sql — back to one cursor per scope
-- identity. A named subscriber's cursor has no place in the old key, so it is
-- deleted first; the shared cursors are kept.
DELETE FROM channel_cursors WHERE subscriber <> '';
ALTER TABLE channel_cursors DROP CONSTRAINT IF EXISTS channel_cursors_pkey;
ALTER TABLE channel_cursors ADD PRIMARY KEY (tenant_id, channel, scope, scope_id);
ALTER TABLE channel_cursors DROP COLUMN IF EXISTS subscriber;
