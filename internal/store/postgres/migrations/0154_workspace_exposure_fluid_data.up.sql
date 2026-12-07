-- 0154_workspace_exposure_fluid_data.up.sql — RFC HR P1 (§1, D5): the data
-- model of a FluidUI surface, kept on the exposure beside its tree.
--
-- fluid_data is a JSON object {rev, values}: the values the surface's nodes
-- bind to by JSON Pointer, with a revision of its own so a data write never
-- moves the tree's. NULL is no data, as is every row before. Mirrors the
-- SQLite volumes section and column pass.
ALTER TABLE workspace_exposures ADD COLUMN IF NOT EXISTS fluid_data TEXT;
