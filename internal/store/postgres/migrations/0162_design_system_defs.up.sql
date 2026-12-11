-- 0162_design_system_defs.up.sql — RFC HM Amendment 4 §A4.9 (P4): a
-- tenant's own FluidUI design systems, stored like skill definitions.
-- Versions per (tenant_id, name), content-addressed (content_sha256 over the
-- name and the body), with an active pointer per (tenant_id, name). The
-- definition is the whole design object the core checked (types, ranges,
-- colours, contrast); a surface that names the design stores what it
-- resolved, so editing a design never changes a surface already open.
-- definition is TEXT, not JSONB: JSONB reorders keys, and a design's theme
-- order is meaningful (auto draws the first theme of the client's scheme).

CREATE TABLE IF NOT EXISTS design_system_defs (
    def_id              TEXT        PRIMARY KEY,
    tenant_id           TEXT        NOT NULL DEFAULT '',
    name                TEXT        NOT NULL,
    version             INTEGER     NOT NULL,
    parent_def_id       TEXT        NOT NULL DEFAULT '',
    definition          TEXT        NOT NULL,
    description         TEXT        NOT NULL DEFAULT '',
    content_sha256      TEXT        NOT NULL,
    created_at          TIMESTAMPTZ NOT NULL,
    created_by_agent_id TEXT        NOT NULL DEFAULT '',
    created_by_run_id   TEXT        NOT NULL DEFAULT '',
    retired             BOOLEAN     NOT NULL DEFAULT FALSE,
    UNIQUE (tenant_id, name, version)
);

CREATE TABLE IF NOT EXISTS design_system_def_active (
    tenant_id            TEXT        NOT NULL DEFAULT '',
    name                 TEXT        NOT NULL,
    def_id               TEXT        NOT NULL,
    promoted_at          TIMESTAMPTZ NOT NULL,
    promoted_by_agent_id TEXT        NOT NULL DEFAULT '',
    PRIMARY KEY (tenant_id, name)
);
