-- 0163_channels_webhooks.up.sql — a runtime channel delivers to outbound
-- webhooks (RFC HX §5A).
--
-- The channel's webhooks, as JSON ([{"name": ..., "params": {...}}]): each
-- message published to the channel is queued for delivery to each of them.
-- NULL = no webhook, so every existing channel behaves exactly as before.
ALTER TABLE channels ADD COLUMN IF NOT EXISTS webhooks JSONB;
