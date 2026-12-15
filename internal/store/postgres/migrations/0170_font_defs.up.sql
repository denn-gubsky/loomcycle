-- 0170_font_defs.up.sql — RFC HM Amendment 5 §A5.1 (P4): a tenant's own
-- WOFF2 font families (FontDef), versioned like design systems. Versions per
-- (tenant_id, name), content-addressed (content_sha256 over the name and the
-- definition, which names each face by its SHA-256), with an active pointer
-- per (tenant_id, name). The face files live in font_files keyed by
-- (tenant_id, sha256), never in a definition's JSON: one file serves every
-- version naming it, and a surface reads a face by (tenant, hash). Every
-- read matches the tenant, so no hash answers for another tenant.
-- font_file_usage is one row per tenant: the row a create locks to serialise
-- the per-tenant bound on stored font bytes, and the usage it last wrote.

CREATE TABLE IF NOT EXISTS font_defs (
    def_id         TEXT        PRIMARY KEY,
    tenant_id      TEXT        NOT NULL DEFAULT '',
    name           TEXT        NOT NULL,
    version        INTEGER     NOT NULL,
    parent_def_id  TEXT        NOT NULL DEFAULT '',
    definition     TEXT        NOT NULL,
    description    TEXT        NOT NULL DEFAULT '',
    content_sha256 TEXT        NOT NULL,
    created_at     TIMESTAMPTZ NOT NULL,
    created_by     TEXT        NOT NULL DEFAULT '',
    retired        BOOLEAN     NOT NULL DEFAULT FALSE,
    UNIQUE (tenant_id, name, version)
);

CREATE TABLE IF NOT EXISTS font_def_active (
    tenant_id   TEXT        NOT NULL DEFAULT '',
    name        TEXT        NOT NULL,
    def_id      TEXT        NOT NULL,
    promoted_at TIMESTAMPTZ NOT NULL,
    promoted_by TEXT        NOT NULL DEFAULT '',
    PRIMARY KEY (tenant_id, name)
);

CREATE TABLE IF NOT EXISTS font_files (
    tenant_id  TEXT        NOT NULL DEFAULT '',
    sha256     TEXT        NOT NULL,
    size       BIGINT      NOT NULL,
    data       BYTEA       NOT NULL,
    created_at TIMESTAMPTZ NOT NULL,
    PRIMARY KEY (tenant_id, sha256)
);

CREATE TABLE IF NOT EXISTS font_file_usage (
    tenant_id TEXT   PRIMARY KEY,
    bytes     BIGINT NOT NULL DEFAULT 0
);
