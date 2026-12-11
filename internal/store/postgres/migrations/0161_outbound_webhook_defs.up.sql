-- 0161_outbound_webhook_defs.up.sql — RFC HX §3.3 (P1): outbound webhooks an
-- agent calls, owned at tenant level (scope 'tenant', scope_id '') or at one
-- user's level (scope 'user', scope_id = the user id). Versions per
-- (tenant_id, scope, scope_id, name), with an active pointer per that key; a
-- run resolves a name at its user's level first, then the tenant's.
-- The definitions are authored outside a run only (RFC HX D3), so a row
-- records the authoring principal (created_by), not an agent or run.
-- definition is TEXT, not JSONB: content_sha256 is computed over the bytes
-- the authoring tool wrote, and JSONB would rewrite them (key order,
-- whitespace), so a stored row would no longer match its own hash.

CREATE TABLE IF NOT EXISTS outbound_webhook_defs (
    def_id         TEXT        PRIMARY KEY,
    tenant_id      TEXT        NOT NULL DEFAULT '',
    scope          TEXT        NOT NULL DEFAULT 'tenant',
    scope_id       TEXT        NOT NULL DEFAULT '',
    name           TEXT        NOT NULL,
    version        INTEGER     NOT NULL,
    parent_def_id  TEXT        NOT NULL DEFAULT '',
    definition     TEXT        NOT NULL,
    description    TEXT        NOT NULL DEFAULT '',
    content_sha256 TEXT        NOT NULL,
    created_at     TIMESTAMPTZ NOT NULL,
    created_by     TEXT        NOT NULL DEFAULT '',
    retired        BOOLEAN     NOT NULL DEFAULT FALSE,
    UNIQUE (tenant_id, scope, scope_id, name, version)
);

CREATE TABLE IF NOT EXISTS outbound_webhook_def_active (
    tenant_id   TEXT        NOT NULL DEFAULT '',
    scope       TEXT        NOT NULL DEFAULT 'tenant',
    scope_id    TEXT        NOT NULL DEFAULT '',
    name        TEXT        NOT NULL,
    def_id      TEXT        NOT NULL,
    promoted_at TIMESTAMPTZ NOT NULL,
    promoted_by TEXT        NOT NULL DEFAULT '',
    PRIMARY KEY (tenant_id, scope, scope_id, name)
);
