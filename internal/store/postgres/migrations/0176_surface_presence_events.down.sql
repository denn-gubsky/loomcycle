-- 0176_surface_presence_events.down.sql — drop RFC IH P3's presence events
-- switch: no member's coming or going is published again.
ALTER TABLE workspace_exposures DROP COLUMN IF EXISTS presence_events;
