-- RFC IU: the model configuration changed while the service runs. Each row of
-- model_config_revisions is one version of one layer (the deployment's, or one
-- tenant's); the highest revision is in force. body is the layer document as
-- text. model_config_policies holds what the operator lets a tenant change,
-- where it differs from the deployment's defaults. Additive; no backfill.
CREATE TABLE IF NOT EXISTS model_config_revisions (
    scope      TEXT        NOT NULL,
    tenant_id  TEXT        NOT NULL,
    revision   BIGINT      NOT NULL,
    body       TEXT        NOT NULL,
    action     TEXT        NOT NULL DEFAULT '',
    created_by TEXT        NOT NULL DEFAULT '',
    created_at TIMESTAMPTZ NOT NULL,
    PRIMARY KEY (scope, tenant_id, revision)
);
CREATE TABLE IF NOT EXISTS model_config_policies (
    tenant_id  TEXT        PRIMARY KEY,
    body       TEXT        NOT NULL,
    updated_by TEXT        NOT NULL DEFAULT '',
    updated_at TIMESTAMPTZ NOT NULL
);
