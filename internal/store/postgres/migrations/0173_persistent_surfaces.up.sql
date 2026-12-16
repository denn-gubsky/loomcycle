-- 0173_persistent_surfaces.up.sql — RFC IH P4a: a FluidUI surface that
-- outlives its run.
--
-- persist is the surface's persistence record, JSON text the lifecycle
-- reads and writes (agent, on_event, persisted_at, persisted_by and the
-- cursors its run had read its channels to); NULL is a surface that closes
-- with its run, as every row before. owner_state is run while a run holds
-- the surface and parked once its run ended and the page was kept;
-- parked_at is when it parked. owner_row records that the page's user had
-- a user row when it was exposed: the deployment keeps rows for its users,
-- so a row missing later was deleted and the owner is gone (owner_gone).
--
-- workspace_exposure_assets holds the pictures and component scripts the
-- tree named, copied from the workspace at the park (D24), so a parked page
-- reads no workspace. Deleted in the same write as the exposure's close and
-- its purge, and with its workspace's row. Mirrors the SQLite volumes
-- section, column pass and index pass.
ALTER TABLE workspace_exposures ADD COLUMN IF NOT EXISTS persist TEXT;
ALTER TABLE workspace_exposures ADD COLUMN IF NOT EXISTS owner_state TEXT NOT NULL DEFAULT 'run';
ALTER TABLE workspace_exposures ADD COLUMN IF NOT EXISTS parked_at TIMESTAMPTZ;
ALTER TABLE workspace_exposures ADD COLUMN IF NOT EXISTS owner_row BOOLEAN NOT NULL DEFAULT FALSE;

-- The persistent=true listing and the per-user count of persistent surfaces.
CREATE INDEX IF NOT EXISTS workspace_exposures_by_user_owner_state ON workspace_exposures (tenant_id, user_id, owner_state);

CREATE TABLE IF NOT EXISTS workspace_exposure_assets (
    tenant_id   TEXT    NOT NULL DEFAULT '',
    exposure_id TEXT    NOT NULL,
    path        TEXT    NOT NULL,
    sha256      TEXT    NOT NULL,
    media_type  TEXT    NOT NULL,
    size        BIGINT  NOT NULL,
    bytes       BYTEA   NOT NULL,
    PRIMARY KEY (tenant_id, exposure_id, path)
);
