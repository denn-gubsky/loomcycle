-- 0156_file_provenance.up.sql — RFC HE F4 + RFC HS S1: who a file came from
-- and which run wrote it, bound to its bytes. Keyed (tenant_id, volume, path);
-- a row describes the file only while the file's sha256 equals the row's, so
-- an overwrite by any other path drops it without anyone clearing it. Written
-- only by the runtime: an owner's inbox put, and File keep / copy / render
-- with `to` into a volume. uploaded_by and written_by hold a user id (a
-- subject erasure clears them); uploaded_at is NULL on a file that was not a
-- person's upload.

CREATE TABLE IF NOT EXISTS file_provenance (
    tenant_id        TEXT        NOT NULL DEFAULT '',
    volume           TEXT        NOT NULL,
    path             TEXT        NOT NULL,
    sha256           TEXT        NOT NULL,
    source           TEXT        NOT NULL DEFAULT '',
    uploaded_by      TEXT        NOT NULL DEFAULT '',
    uploaded_at      TIMESTAMPTZ,
    media_type       TEXT        NOT NULL DEFAULT '',
    run_id           TEXT        NOT NULL DEFAULT '',
    written_by       TEXT        NOT NULL DEFAULT '',
    written_by_run   TEXT        NOT NULL DEFAULT '',
    written_by_agent TEXT        NOT NULL DEFAULT '',
    created_at       TIMESTAMPTZ NOT NULL,
    PRIMARY KEY (tenant_id, volume, path)
);
