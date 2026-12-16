-- 0176_surface_presence_events.up.sql — RFC IH P3: presence on a shared
-- FluidUI surface.
--
-- presence_events is the owning agent's opt-in (Surface op=open or op=share
-- with presence_events: true) to be told on the surface's input channel when
-- a member comes or goes (§6.8, D12). It is read by whichever replica holds
-- the member's page, so it lives on the row. FALSE for every row before:
-- presence is then only read, with Surface op=state. Mirrors the SQLite
-- volumes section and column pass.
ALTER TABLE workspace_exposures ADD COLUMN IF NOT EXISTS presence_events BOOLEAN NOT NULL DEFAULT FALSE;
