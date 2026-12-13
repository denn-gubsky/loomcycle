-- 0164_outbound_webhook_deliveries.down.sql — drop RFC HX P3's outbox: queued
-- outbound webhook sends are lost and never attempted.
DROP TABLE IF EXISTS outbound_webhook_deliveries;
