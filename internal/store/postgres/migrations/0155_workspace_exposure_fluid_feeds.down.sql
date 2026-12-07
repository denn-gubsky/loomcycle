-- 0155_workspace_exposure_fluid_feeds.down.sql — drop RFC HR P2's feeds and
-- feed lease: a surface keeps its tree and data model only.
DROP INDEX IF EXISTS workspace_exposures_fed;
ALTER TABLE workspace_exposures DROP COLUMN IF EXISTS feed_lease_expires_at;
ALTER TABLE workspace_exposures DROP COLUMN IF EXISTS feed_lease_holder;
ALTER TABLE workspace_exposures DROP COLUMN IF EXISTS fluid_feeds;
