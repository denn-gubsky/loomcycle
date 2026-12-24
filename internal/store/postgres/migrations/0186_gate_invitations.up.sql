-- 0186_gate_invitations.up.sql — RFC IV P1: a person invited to an identity
-- gate by address, before their first sign-in there.
--
-- (tenant_id, subject) is the user the person becomes. email_norm finds the
-- invitation at that first sign-in only; the sign-in writes the provider's own
-- id into user_identities and used_at here, in one transaction, and the
-- address is never read again. An open row (used_at and ended_at NULL) holds
-- its (gate, address) in every tenant, expired or not, until it is ended: the
-- index cannot ask the clock. issuer is the gate's provider when the row was
-- made: only that provider's word redeems it. issued_by_manager marks an auth:manage
-- credential's, which a rise in the user's authority ends. No secret is kept.
-- Mirrors the SQLite schema_auth section.
CREATE TABLE IF NOT EXISTS gate_invitations (
    id                TEXT        PRIMARY KEY,
    tenant_id         TEXT        NOT NULL,
    gate              TEXT        NOT NULL,
    issuer            TEXT        NOT NULL,
    email_norm        TEXT        NOT NULL,
    subject           TEXT        NOT NULL,
    note              TEXT        NOT NULL DEFAULT '',
    created_by        TEXT        NOT NULL DEFAULT '',
    issued_by_manager BOOLEAN     NOT NULL DEFAULT FALSE,
    created_at        TIMESTAMPTZ NOT NULL,
    expires_at        TIMESTAMPTZ NOT NULL,
    used_at           TIMESTAMPTZ,
    used_subject      TEXT        NOT NULL DEFAULT '',
    ended_at          TIMESTAMPTZ
);

CREATE UNIQUE INDEX IF NOT EXISTS gate_invitations_open ON gate_invitations (gate, email_norm)
    WHERE used_at IS NULL AND ended_at IS NULL;
CREATE INDEX IF NOT EXISTS gate_invitations_by_subject ON gate_invitations (tenant_id, subject);
