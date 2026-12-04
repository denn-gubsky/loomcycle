-- 0153_workspace_exposure_fluid.up.sql — RFC HM P1 (D7): the tree of a
-- FluidUI surface, kept on the exposure that shows it.
--
-- fluid_tree is a JSON object {rev, root}: the UI the agent last sent, which
-- the core checks the surface's events against. NULL is an exposure that is
-- not a surface, as is every row before. Mirrors the SQLite volumes section
-- and column pass.
ALTER TABLE workspace_exposures ADD COLUMN IF NOT EXISTS fluid_tree TEXT;
