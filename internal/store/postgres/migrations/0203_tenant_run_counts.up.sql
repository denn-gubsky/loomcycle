-- 0203_tenant_run_counts.up.sql — how many runs of a tenant each replica works
-- on (RFC JM phase 4; concurrency.max_concurrent_runs_per_tenant).
--
-- Each replica writes only its own rows, as absolute numbers; the tenant's
-- count is the sum over the replicas that have a row in `replicas`. A dead
-- replica's rows therefore stop counting the moment the sweeper removes it,
-- and the sweeper deletes them later. waiting says that replica has runs of
-- the tenant waiting on the cap. A row is deleted when both are nothing.
CREATE TABLE IF NOT EXISTS tenant_run_counts (
  tenant_id    TEXT NOT NULL,
  replica_id   TEXT NOT NULL,
  active_count INTEGER NOT NULL CHECK (active_count >= 0),
  waiting      BOOLEAN NOT NULL DEFAULT FALSE,
  updated_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
  PRIMARY KEY (tenant_id, replica_id)
);
