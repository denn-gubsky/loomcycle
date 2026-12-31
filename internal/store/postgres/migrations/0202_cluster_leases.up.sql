-- 0202_cluster_leases.up.sql — session locks as rows (RFC JM phase 3).
--
-- cluster.session_lock: lease replaces the advisory lock that pins one
-- connection for each computing continuation. A row is one held lock; it is
-- deleted when the holder lets go, and may be taken by another replica once
-- expires_at has passed. expires_at is always the database's clock.
--
-- epoch numbers each taking of any lease, from one sequence, so a number is
-- never used again, not even after a row was deleted: a write that carries the
-- epoch of a lost lease (the fence of AppendEvent and FinishRun) can never
-- match a later holder's.
--
-- expires_at has no index on purpose: it changes with every renewal, and
-- without one the update stays inside the row's page.
CREATE SEQUENCE IF NOT EXISTS cluster_lease_epoch AS BIGINT;
CREATE TABLE IF NOT EXISTS cluster_leases (
  name       TEXT PRIMARY KEY,
  replica_id TEXT NOT NULL,
  nonce      TEXT NOT NULL,
  epoch      BIGINT NOT NULL DEFAULT nextval('cluster_lease_epoch'),
  expires_at TIMESTAMPTZ NOT NULL
);

-- How each replica locks sessions ('advisory' or 'lease'). Replicas that lock
-- differently do not see each other's locks, so one that would differ from the
-- live ones refuses to start. NULL is an older binary: advisory.
ALTER TABLE replicas ADD COLUMN IF NOT EXISTS session_lock TEXT;
