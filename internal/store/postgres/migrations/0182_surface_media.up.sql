-- 0182_surface_media.up.sql — RFC IR P1: the surface media store. The
-- pictures, video and audio a FluidUI surface pins from a tenant's
-- documents, volumes or run inbox, held once per tenant under the SHA-256 of
-- their checked, metadata-stripped bytes; a page loads one by (tenant, hash).
-- surface_media_refs names which exposure (surface) refers to which media: a
-- media no exposure refers to is collected once older than a grace, and
-- created_at is moved to now by a re-put so the grace restarts.
-- surface_media_usage is one row per tenant: the bytes it stores, kept by
-- every writer in the same transaction, and the row each writer locks to
-- serialise a tenant's puts, ref changes and collection.

CREATE TABLE IF NOT EXISTS surface_media (
    tenant_id  TEXT        NOT NULL DEFAULT '',
    sha256     TEXT        NOT NULL,
    media_type TEXT        NOT NULL,
    size       BIGINT      NOT NULL,
    width      INTEGER     NOT NULL DEFAULT 0,
    height     INTEGER     NOT NULL DEFAULT 0,
    frames     INTEGER     NOT NULL DEFAULT 0,
    data       BYTEA       NOT NULL,
    created_at TIMESTAMPTZ NOT NULL,
    PRIMARY KEY (tenant_id, sha256)
);

CREATE INDEX IF NOT EXISTS surface_media_by_created_at ON surface_media (created_at);

CREATE TABLE IF NOT EXISTS surface_media_refs (
    tenant_id   TEXT NOT NULL DEFAULT '',
    exposure_id TEXT NOT NULL,
    sha256      TEXT NOT NULL,
    PRIMARY KEY (tenant_id, exposure_id, sha256)
);

CREATE INDEX IF NOT EXISTS surface_media_refs_by_sha256 ON surface_media_refs (tenant_id, sha256);

CREATE TABLE IF NOT EXISTS surface_media_usage (
    tenant_id TEXT   PRIMARY KEY,
    bytes     BIGINT NOT NULL DEFAULT 0
);
