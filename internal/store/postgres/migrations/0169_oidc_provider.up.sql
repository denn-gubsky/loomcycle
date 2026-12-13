-- 0169_oidc_provider.up.sql — RFC ID part C: loomcycle as an OpenID Connect
-- provider.
--
-- oidc_signing_keys holds the runtime-wide id_token signing keys (ES256).
-- private_sealed is the private key sealed under LOOMCYCLE_SECRET_KEY (the
-- JSON of a credential envelope), never the key itself; public_jwk is what
-- the JWKS endpoint publishes. A key signs from active_at until a newer key's
-- active_at; rotation adds a key ahead of its active_at, so relying parties
-- can fetch it first, and deletes keys past their overlap. generation is
-- unique so that replicas rotating at once mint one key between them.

CREATE TABLE IF NOT EXISTS oidc_signing_keys (
    kid            TEXT        PRIMARY KEY,
    public_jwk     TEXT        NOT NULL,
    private_sealed TEXT        NOT NULL,
    created_at     TIMESTAMPTZ NOT NULL,
    active_at      TIMESTAMPTZ NOT NULL,
    generation     BIGINT      NOT NULL UNIQUE
);

-- An OpenID Connect sign-in's granted scopes and the relying party's nonce,
-- carried from the authorize request through the code to the id_token. ''
-- for a plain OAuth sign-in, which is every row before.
ALTER TABLE oauth_codes ADD COLUMN IF NOT EXISTS oidc_scope TEXT NOT NULL DEFAULT '';
ALTER TABLE oauth_codes ADD COLUMN IF NOT EXISTS nonce TEXT NOT NULL DEFAULT '';
ALTER TABLE oauth_refresh_families ADD COLUMN IF NOT EXISTS oidc_scope TEXT NOT NULL DEFAULT '';
