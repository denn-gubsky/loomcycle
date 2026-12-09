-- 0159_workspace_exposure_fluid_design.down.sql — drop RFC HM Amendment 4's
-- design column: a surface draws its own look again.
ALTER TABLE workspace_exposures DROP COLUMN IF EXISTS fluid_design;
