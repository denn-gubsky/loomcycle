-- 0170_deployment_identity.up.sql — RFC IF Q3a: the deployment id.
--
-- One row (singleton = 1) every replica shares: a random 128-bit id as 32
-- lower-case hex digits, written by the first boot. The first 8 hex digits
-- of its SHA-256 label the shared tenant "" in the git commit author's
-- fallback address, so two single-tenant deployments on one forge never
-- share an address. Replicas booting at once insert with ON CONFLICT DO
-- NOTHING and then read, so they all keep the one row that landed. A
-- snapshot restore replaces the id with the source's, so a moved deployment
-- keeps its commit addresses.

CREATE TABLE IF NOT EXISTS deployment_identity (
    singleton     INTEGER     PRIMARY KEY CHECK (singleton = 1),
    deployment_id TEXT        NOT NULL,
    created_at    TIMESTAMPTZ NOT NULL
);
