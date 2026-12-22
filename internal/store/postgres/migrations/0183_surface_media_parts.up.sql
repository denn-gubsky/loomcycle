-- 0183_surface_media_parts.up.sql — RFC IR P2: surface media held in parts.
-- A bytea value ends at 1 GiB and is read whole, so a video or audio file is
-- kept as 1 MiB rows of surface_media_parts under a blob id, and its
-- surface_media row names that blob (blob_id '' = the bytes are in data, as
-- every picture's are). A file is written as a stage first, since its hash is
-- known only at its end: surface_media_stages is one row per file being
-- written, whose size already counts in the tenant's usage. touched_at moves
-- with each part, so a stage nobody writes any more is collected and its
-- bytes given back; sealed stops the parts from changing while they are
-- hashed and committed.

ALTER TABLE surface_media ADD COLUMN IF NOT EXISTS duration_ms BIGINT NOT NULL DEFAULT 0;
ALTER TABLE surface_media ADD COLUMN IF NOT EXISTS blob_id TEXT NOT NULL DEFAULT '';

CREATE TABLE IF NOT EXISTS surface_media_parts (
    blob_id TEXT    NOT NULL,
    idx     INTEGER NOT NULL,
    data    BYTEA   NOT NULL,
    PRIMARY KEY (blob_id, idx)
);

-- Video and audio are compressed already: do not try again on every write.
ALTER TABLE surface_media_parts ALTER COLUMN data SET STORAGE EXTERNAL;

CREATE TABLE IF NOT EXISTS surface_media_stages (
    id         TEXT        PRIMARY KEY,
    tenant_id  TEXT        NOT NULL DEFAULT '',
    size       BIGINT      NOT NULL,
    sealed     INTEGER     NOT NULL DEFAULT 0,
    touched_at TIMESTAMPTZ NOT NULL
);

CREATE INDEX IF NOT EXISTS surface_media_stages_by_touched_at ON surface_media_stages (touched_at);
