-- 0209_run_verdicts.up.sql — how each hold for review ended, and who ended it (RFC JT).
--
-- The run's transcript has the verdict too, without the person. They are here
-- so that an erasure can clear the name (ruled_by) and keep the verdict. The
-- rows go with their run.
CREATE TABLE IF NOT EXISTS run_verdicts (
  run_id          TEXT NOT NULL,
  round           INTEGER NOT NULL,
  at              TIMESTAMPTZ NOT NULL,
  verdict         TEXT NOT NULL,
  ruled_by        TEXT NOT NULL DEFAULT '',
  ruled_by_tenant TEXT NOT NULL DEFAULT '',
  PRIMARY KEY (run_id, round, at)
);
