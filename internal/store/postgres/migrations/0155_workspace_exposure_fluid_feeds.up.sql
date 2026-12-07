-- 0155_workspace_exposure_fluid_feeds.up.sql — RFC HR P2: the feeds of a
-- FluidUI surface, and the lease under which one replica at a time runs them.
--
-- fluid_feeds is the surface's declared feeds as JSON text, each channel
-- feed with its cursor; NULL is no feeds, as is every row before. A feed's
-- own write moves fluid_data and fluid_feeds in one update.
-- feed_lease_holder and feed_lease_expires_at are the feed runner's lease,
-- kept in the store as the singleton sweepers keep theirs: another replica
-- takes the surface's feeds over once it lapses. A NULL or '' holder is no
-- lease.
--
-- The partial index serves the feed runner's discovery (every tenant's live
-- rows with feeds). Mirrors the SQLite volumes section, column pass and
-- index pass.
ALTER TABLE workspace_exposures ADD COLUMN IF NOT EXISTS fluid_feeds TEXT;
ALTER TABLE workspace_exposures ADD COLUMN IF NOT EXISTS feed_lease_holder TEXT;
ALTER TABLE workspace_exposures ADD COLUMN IF NOT EXISTS feed_lease_expires_at TIMESTAMPTZ;
CREATE INDEX IF NOT EXISTS workspace_exposures_fed ON workspace_exposures (id) WHERE closed_at IS NULL AND fluid_feeds IS NOT NULL;
