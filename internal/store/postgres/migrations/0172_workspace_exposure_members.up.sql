-- 0172_workspace_exposure_members.up.sql — RFC IH P1: several people in one
-- FluidUI surface.
--
-- workspace_exposure_members holds a surface's members: users and groups of
-- the surface's own tenant, each a viewer or a participant (D1, D2). The
-- owner, the exposure's user, is never a row. Who may open a page is still
-- decided on every request from the exposure, its workspace and these rows,
-- each read in the caller's tenant. The rows go in the same write as the
-- exposure's close. The member index serves the "shared with me" listing.
--
-- viewer_lease_expires_at is the latest page lease a viewer took (D14): it
-- keeps the page from going idle, as lease_expires_at does, and holds no
-- parked run, which lease_expires_at does. NULL is none, as for every row
-- before. Mirrors the SQLite volumes section and column pass.
CREATE TABLE IF NOT EXISTS workspace_exposure_members (
    tenant_id       TEXT        NOT NULL DEFAULT '',
    exposure_id     TEXT        NOT NULL,
    kind            TEXT        NOT NULL,
    member_id       TEXT        NOT NULL,
    role            TEXT        NOT NULL,
    granted_by_kind TEXT        NOT NULL DEFAULT '',
    granted_by      TEXT        NOT NULL DEFAULT '',
    created_at      TIMESTAMPTZ NOT NULL,
    expires_at      TIMESTAMPTZ,
    PRIMARY KEY (tenant_id, exposure_id, kind, member_id)
);
CREATE INDEX IF NOT EXISTS workspace_exposure_members_by_member ON workspace_exposure_members (tenant_id, kind, member_id);

ALTER TABLE workspace_exposures ADD COLUMN IF NOT EXISTS viewer_lease_expires_at TIMESTAMPTZ;

-- shared marks a surface with members, shared_with_feeds a share that opted
-- in to showing the surface's feeds to them (D11). A member write and a
-- feeds write each check the other's side on this row, in their own
-- statement, so neither can slip past the other.
ALTER TABLE workspace_exposures ADD COLUMN IF NOT EXISTS shared BOOLEAN NOT NULL DEFAULT FALSE;
ALTER TABLE workspace_exposures ADD COLUMN IF NOT EXISTS shared_with_feeds BOOLEAN NOT NULL DEFAULT FALSE;
