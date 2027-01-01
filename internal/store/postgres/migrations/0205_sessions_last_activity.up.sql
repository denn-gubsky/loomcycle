-- 0205_sessions_last_activity.up.sql — when something last happened in a chat
-- (RFC JM phase 5). Listing chats and finding old ones read this column, and no
-- longer add up every chat's runs.
--
-- The value is the latest started_at or completed_at of the chat's runs, or
-- created_at for a chat without runs. Deleting a run does not lower it.
--
-- Triggers keep it, and not the code, because a dozen statements start or end a
-- run, and an older binary on this database must keep it too.
ALTER TABLE sessions ADD COLUMN IF NOT EXISTS last_activity_at TIMESTAMPTZ;

CREATE OR REPLACE FUNCTION sessions_first_activity() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  NEW.last_activity_at := COALESCE(NEW.last_activity_at, NEW.created_at);
  RETURN NEW;
END $$;

DROP TRIGGER IF EXISTS sessions_first_activity ON sessions;
CREATE TRIGGER sessions_first_activity BEFORE INSERT ON sessions
  FOR EACH ROW EXECUTE FUNCTION sessions_first_activity();

-- A chat whose value is still missing gets the full one, not this run's: an old
-- run may be written late. A run's time that moves back is read again in full.
CREATE OR REPLACE FUNCTION runs_session_activity() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
  seen  TIMESTAMPTZ := GREATEST(NEW.started_at, NEW.completed_at);
  moved_back BOOLEAN := TG_OP = 'UPDATE' AND seen < GREATEST(OLD.started_at, OLD.completed_at);
BEGIN
  UPDATE sessions s
     SET last_activity_at = CASE WHEN moved_back OR s.last_activity_at IS NULL
           THEN (SELECT MAX(GREATEST(r.started_at, r.completed_at)) FROM runs r WHERE r.session_id = s.id)
           ELSE seen END
   WHERE s.id = NEW.session_id
     AND (moved_back OR s.last_activity_at IS NULL OR s.last_activity_at < seen);
  RETURN NULL;
END $$;

DROP TRIGGER IF EXISTS runs_session_activity ON runs;
CREATE TRIGGER runs_session_activity AFTER INSERT OR UPDATE OF started_at, completed_at ON runs
  FOR EACH ROW EXECUTE FUNCTION runs_session_activity();

-- The chats that exist are filled in by the online job of this name. Without any
-- there is nothing to fill in.
INSERT INTO online_jobs (name, started_at, done_at)
SELECT 'sessions_last_activity', now(), now() WHERE NOT EXISTS (SELECT 1 FROM sessions)
ON CONFLICT (name) DO NOTHING;
