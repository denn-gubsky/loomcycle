-- 0192_oidc_alg_signing_keys.up.sql — RFC JD §5.5: id_token signing keys of an
-- algorithm other than ES256 (ML-DSA-65 today).
--
-- A table of its own, not a column on oidc_signing_keys: a server of an older
-- version (a rolling upgrade, a rollback) takes the newest row there as its
-- ES256 signer whatever it holds, and would fail every OpenID Connect sign-in.
-- The columns mean what they mean there; generation is unique per algorithm.

CREATE TABLE IF NOT EXISTS oidc_alg_signing_keys (
    kid            TEXT        PRIMARY KEY,
    alg            TEXT        NOT NULL,
    public_jwk     TEXT        NOT NULL,
    private_sealed TEXT        NOT NULL,
    created_at     TIMESTAMPTZ NOT NULL,
    active_at      TIMESTAMPTZ NOT NULL,
    generation     BIGINT      NOT NULL,
    UNIQUE (alg, generation)
);
