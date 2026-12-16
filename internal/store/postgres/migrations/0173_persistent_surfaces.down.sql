-- 0173_persistent_surfaces.down.sql — drop RFC IH P4a's persistent
-- surfaces: every surface closes with its run again.
DROP TABLE IF EXISTS workspace_exposure_assets;
DROP INDEX IF EXISTS workspace_exposures_by_user_owner_state;
ALTER TABLE workspace_exposures DROP COLUMN IF EXISTS owner_row;
ALTER TABLE workspace_exposures DROP COLUMN IF EXISTS parked_at;
ALTER TABLE workspace_exposures DROP COLUMN IF EXISTS owner_state;
ALTER TABLE workspace_exposures DROP COLUMN IF EXISTS persist;
