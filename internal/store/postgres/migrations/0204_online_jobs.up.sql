-- 0204_online_jobs.up.sql — work on a large table that runs while the cluster
-- serves (RFC JM phase 5; internal/store/postgres/online_jobs.go).
--
-- One row per job that ran: done_at when it finished, error when its last try
-- failed. Whether an index job is done is read off the index itself, not off
-- this row, so a dropped or invalid index is built again.
CREATE TABLE IF NOT EXISTS online_jobs (
  name       TEXT PRIMARY KEY,
  started_at TIMESTAMPTZ NOT NULL,
  done_at    TIMESTAMPTZ,
  error      TEXT NOT NULL DEFAULT ''
);
