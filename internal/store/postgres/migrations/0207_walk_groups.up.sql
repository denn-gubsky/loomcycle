-- 0207_walk_groups.up.sql — a shared limit on team walks, with a queue (RFC JR).
--
-- walk_places holds one row per walk of a group that runs or waits. Whether it
-- counts is runs.status, read by the run's primary key, so a run frees its
-- place however it ends; a row whose run has ended is deleted by the next
-- decision or queue pass. The table stays as small as the work in progress,
-- which is why `runs` needs no column or index for this.
CREATE TABLE IF NOT EXISTS walk_groups (
  tenant_id   TEXT NOT NULL DEFAULT '',
  name        TEXT NOT NULL,
  max_running INTEGER NOT NULL CHECK (max_running >= 1),
  updated_at  TIMESTAMPTZ NOT NULL,
  updated_by  TEXT NOT NULL DEFAULT '',
  PRIMARY KEY (tenant_id, name)
);

-- seq is the order walks are started in: it is drawn under the group's lock.
CREATE TABLE IF NOT EXISTS walk_places (
  seq         BIGSERIAL PRIMARY KEY,
  run_id      TEXT NOT NULL UNIQUE,
  tenant_id   TEXT NOT NULL DEFAULT '',
  group_name  TEXT NOT NULL,
  chunk_scope TEXT NOT NULL DEFAULT '',
  chunk_id    TEXT NOT NULL DEFAULT '',
  waited      BOOLEAN NOT NULL DEFAULT FALSE
);
CREATE INDEX IF NOT EXISTS walk_places_group ON walk_places (tenant_id, group_name, seq);
