-- 0177_workspace_exposure_presence.up.sql — RFC IH P3 review follow-up:
-- who has a shared surface's page open, one row per open stream and one
-- per person.
--
-- A row with a stream id is one open page, refreshed at most every 15 s
-- and removed when the page goes; a person is present while one of theirs
-- is fresh. The row with stream '' is the person's last_seen, written when
-- a page of theirs goes, so last_seen holds for the documented day however
-- many people come and go. Written only by the core, read only by the
-- owning agent (Surface op=state with_members). Deleted with the surface's
-- close and its purge. Mirrors the SQLite volumes section.
CREATE TABLE IF NOT EXISTS workspace_exposure_presence (
    tenant_id   TEXT        NOT NULL DEFAULT '',
    exposure_id TEXT        NOT NULL,
    subject     TEXT        NOT NULL,
    stream      TEXT        NOT NULL DEFAULT '',
    role        TEXT        NOT NULL DEFAULT '',
    seen_at     TIMESTAMPTZ NOT NULL,
    PRIMARY KEY (tenant_id, exposure_id, subject, stream)
);
