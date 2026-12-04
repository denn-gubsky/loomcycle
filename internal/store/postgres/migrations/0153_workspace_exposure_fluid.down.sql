-- 0153_workspace_exposure_fluid.down.sql — drop RFC HM's tree column: no
-- exposure is a surface any more.
ALTER TABLE workspace_exposures DROP COLUMN IF EXISTS fluid_tree;
