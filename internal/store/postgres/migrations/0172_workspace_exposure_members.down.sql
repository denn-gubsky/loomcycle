-- 0172_workspace_exposure_members.down.sql — drop RFC IH P1's members: a
-- surface is its owner's alone again.
ALTER TABLE workspace_exposures DROP COLUMN IF EXISTS shared_with_feeds;
ALTER TABLE workspace_exposures DROP COLUMN IF EXISTS shared;
ALTER TABLE workspace_exposures DROP COLUMN IF EXISTS viewer_lease_expires_at;
DROP TABLE IF EXISTS workspace_exposure_members;
