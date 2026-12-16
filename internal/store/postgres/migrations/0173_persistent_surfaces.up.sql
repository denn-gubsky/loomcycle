-- 0173_persistent_surfaces.up.sql — RFC IH P4a: a FluidUI surface that
-- outlives its run.
--
-- persist is the surface's persistence record, JSON text the lifecycle
-- reads and writes (agent, on_event, persisted_at, persisted_by and the
-- cursors its run had read its channels to); NULL is a surface that closes
-- with its run, as every row before. owner_state is run while a run holds
-- the surface and parked once its run ended and the page was kept;
-- parked_at is when it parked.
--
-- user_deletions marks each deletion of a user row (RFC IH §6.13.5): a
-- missing row alone cannot tell a deleted owner from a deployment that
-- keeps no user rows, so a persistent surface whose owner was deleted after
-- it was made reads this, and closes owner_gone. Written in the same
-- transaction as the delete; never removed, so a user made again under the
-- same subject does not bring back the old one's surfaces.
--
-- workspace_exposure_assets holds the pictures and component scripts the
-- tree named, copied from the workspace at the park (D24), so a parked page
-- reads no workspace. Deleted in the same write as the exposure's close and
-- its purge, and with its workspace's row. Mirrors the SQLite volumes
-- section, column pass and index pass.
ALTER TABLE workspace_exposures ADD COLUMN IF NOT EXISTS persist TEXT;
ALTER TABLE workspace_exposures ADD COLUMN IF NOT EXISTS owner_state TEXT NOT NULL DEFAULT 'run';
ALTER TABLE workspace_exposures ADD COLUMN IF NOT EXISTS parked_at TIMESTAMPTZ;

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

CREATE TABLE IF NOT EXISTS user_deletions (
    tenant_id  TEXT        NOT NULL DEFAULT '',
    subject    TEXT        NOT NULL,
    deleted_at TIMESTAMPTZ NOT NULL,
    PRIMARY KEY (tenant_id, subject, deleted_at)
);

-- A user erased before this migration has a tombstone and no mark: each
-- gets one at its erasure's time.
INSERT INTO user_deletions (tenant_id, subject, deleted_at)
    SELECT tenant_id, subject, erased_at FROM users WHERE erased_at IS NOT NULL
    ON CONFLICT DO NOTHING;
