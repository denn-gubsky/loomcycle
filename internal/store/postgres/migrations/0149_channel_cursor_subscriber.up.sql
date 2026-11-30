-- 0149_channel_cursor_subscriber.up.sql — RFC HL §1.1: a cursor per
-- subscriber.
--
-- A channel kept one committed cursor per (tenant, channel, scope,
-- scope_id), so two readers of one scope identity took each other's
-- messages. A run that listens to a channel reads under its own subscriber
-- ('run:<run id>'); '' is the shared cursor every other reader keeps using.
-- Every row before is the shared cursor, so nothing is rewritten. Mirrors
-- the SQLite column pass, the widened-key rebuild and
-- uniq_channel_cursors_subscriber.
ALTER TABLE channel_cursors ADD COLUMN IF NOT EXISTS subscriber TEXT NOT NULL DEFAULT '';
ALTER TABLE channel_cursors DROP CONSTRAINT IF EXISTS channel_cursors_pkey;
ALTER TABLE channel_cursors ADD PRIMARY KEY (tenant_id, channel, scope, scope_id, subscriber);
