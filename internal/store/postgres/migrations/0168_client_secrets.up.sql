-- 0168_client_secrets.up.sql — RFC ID part C: the secrets of a confidential
-- ClientDef (a server-side app that authenticates to the token endpoint).
--
-- secret_hash is the hex SHA-256 of a 256-bit server-generated secret, shown
-- once at create or rotate_secret and never stored. A rotation adds a row and
-- sets the older live rows' expires_at to the end of the overlap, so the app
-- can move to the new secret without a gap. NULL expires_at has no end.
-- Kept apart from client_defs: a definition version never carries a secret.

CREATE TABLE IF NOT EXISTS client_secrets (
    secret_hash TEXT        PRIMARY KEY,
    client_id   TEXT        NOT NULL,
    created_at  TIMESTAMPTZ NOT NULL,
    expires_at  TIMESTAMPTZ,
    created_by  TEXT        NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS client_secrets_by_client ON client_secrets (client_id);

-- Whether an app sign-in was made by a confidential client: a client later
-- turned public (a config edit, a ClientDef update) must not refresh it with
-- no secret. false for every sign-in before.
ALTER TABLE oauth_refresh_families ADD COLUMN IF NOT EXISTS client_confidential BOOLEAN NOT NULL DEFAULT false;
