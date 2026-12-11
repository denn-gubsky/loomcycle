-- 0161_outbound_webhook_defs.down.sql — drop RFC HX's outbound webhook
-- definitions: an agent then has no stored endpoint to call.
DROP TABLE IF EXISTS outbound_webhook_def_active;
DROP TABLE IF EXISTS outbound_webhook_defs;
