-- 0195_identity_unlinks.up.sql — an unlinked sign-in account stays out, and
-- an app sign-in records the gate behind a pasted token.
--
-- user_identity_unlinks holds each provider account a person or an operator
-- unlinked: the gate would otherwise link it again at its next sign-in, when
-- it names the same user for it. A row only refuses. A link of the account by
-- somebody who may bring it back deletes it, in the transaction that writes the
-- identity. subject is the user it was unlinked from: what a user delete and
-- an erasure find the row by, and whom an operator links it back to.
-- by_operator says that an operator unlinked it, and then only an operator's
-- link or a later invitation of an operator's brings it back.
--
-- issuing_gate is the gate that issued the token the approving session was
-- opened with, '' when there was none and for every row before. gate stays the
-- gate the token was pasted at. IF NOT EXISTS: the memory_embeddings repair
-- test rewinds the version pointer and replays every later migration.
-- Mirrors the SQLite schema_auth section and columnsSection3.
CREATE TABLE IF NOT EXISTS user_identity_unlinks (
    tenant_id        TEXT        NOT NULL DEFAULT '',
    gate             TEXT        NOT NULL,
    issuer           TEXT        NOT NULL DEFAULT '',
    external_subject TEXT        NOT NULL,
    subject          TEXT        NOT NULL,
    unlinked_at      TIMESTAMPTZ NOT NULL,
    by_operator      BOOLEAN     NOT NULL DEFAULT FALSE,
    PRIMARY KEY (tenant_id, gate, issuer, external_subject)
);
CREATE INDEX IF NOT EXISTS user_identity_unlinks_by_subject ON user_identity_unlinks (tenant_id, subject);

ALTER TABLE oauth_codes            ADD COLUMN IF NOT EXISTS issuing_gate TEXT NOT NULL DEFAULT '';
ALTER TABLE oauth_refresh_families ADD COLUMN IF NOT EXISTS issuing_gate TEXT NOT NULL DEFAULT '';
