-- 0189_channel_messages_by_scope_visible.up.sql — the streams of a channel
-- with something new (RFC HX P4b).
--
-- The channel-webhook feed lists the users of a user-scope channel that have a
-- message newer than its watermark (ChannelActiveScopeIDs). The existing
-- channel_messages_by_visible index leads with scope_id, so that query would
-- read every message of the channel; this one puts visible_at before scope_id,
-- so it reads only the messages after the watermark.
CREATE INDEX IF NOT EXISTS channel_messages_by_scope_visible
    ON channel_messages(tenant_id, channel, scope, visible_at, scope_id);
