-- 0154_workspace_exposure_fluid_data.down.sql — drop RFC HR's data model
-- column: a surface keeps only its tree.
ALTER TABLE workspace_exposures DROP COLUMN IF EXISTS fluid_data;
