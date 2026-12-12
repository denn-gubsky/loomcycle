-- 0165_memory_prev.up.sql — RFC HW §3.5: the one previous value a Memory key
-- keeps. An overwrite or a delete through the Memory tool or the Memory routes
-- moves the old value here in the same transaction, replacing the one there;
-- Memory op=restore swaps it back. set_at is the value's own last write,
-- replaced_at when it was set aside (the sweep removes it after
-- storage.deleted_retention_days), deleted_at only when a delete did it. The
-- provenance and expiry travel with the value: a previous value ends with the
-- key's own TTL.
CREATE TABLE IF NOT EXISTS memory_prev (
    tenant_id         TEXT        NOT NULL DEFAULT '',
    scope             TEXT        NOT NULL,
    scope_id          TEXT        NOT NULL,
    key               TEXT        NOT NULL,
    value             JSONB       NOT NULL,
    expires_at        TIMESTAMPTZ,
    created_at        TIMESTAMPTZ NOT NULL,
    set_at            TIMESTAMPTZ NOT NULL,
    replaced_at       TIMESTAMPTZ NOT NULL,
    deleted_at        TIMESTAMPTZ,
    origin            TEXT,
    class             TEXT,
    source_session_id TEXT,
    source_run_id     TEXT,
    observed_at       TIMESTAMPTZ,
    valid_at          TIMESTAMPTZ,
    invalid_at        TIMESTAMPTZ,
    PRIMARY KEY (tenant_id, scope, scope_id, key)
);

CREATE INDEX IF NOT EXISTS memory_prev_by_replaced_at ON memory_prev(replaced_at);
CREATE INDEX IF NOT EXISTS memory_prev_by_expires_at ON memory_prev(expires_at) WHERE expires_at IS NOT NULL;
