-- 0201_admin_token_used.up.sql — this deployment has had an admin operator
-- token.
--
-- With no LOOMCYCLE_AUTH_TOKEN and no config principal, authentication rests
-- on the admin operator tokens. When the last one ends, a server that is
-- running stays closed, but one that starts then finds no credential, which
-- looks the same as an installation that never had any, and that one runs in
-- open mode. The one row here tells the two apart: the boot check refuses to
-- open a deployment that has it.
--
-- The token rows cannot answer this: the sweep deletes an expired one. The row
-- is written in the transaction that stores an admin token, and nothing
-- deletes it.
--
-- The INSERT marks a deployment that has an admin token row now, live, retired
-- or expired. One whose admin tokens all expired and were swept before this
-- migration leaves no trace and is not marked.
--
-- IF NOT EXISTS and ON CONFLICT: the memory_embeddings repair test rewinds the
-- version pointer and replays every later migration.
CREATE TABLE IF NOT EXISTS admin_token_used (
    singleton     INTEGER     PRIMARY KEY CHECK (singleton = 1),
    first_used_at TIMESTAMPTZ NOT NULL
);

INSERT INTO admin_token_used (singleton, first_used_at)
SELECT 1, MIN(created_at) FROM operator_token_defs
 WHERE allowed_scopes @> '["substrate:admin"]'::jsonb
HAVING COUNT(*) > 0
ON CONFLICT (singleton) DO NOTHING;
