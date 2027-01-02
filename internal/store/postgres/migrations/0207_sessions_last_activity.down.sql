DROP TRIGGER IF EXISTS runs_session_activity ON runs;
DROP FUNCTION IF EXISTS runs_session_activity();
DROP TRIGGER IF EXISTS sessions_first_activity ON sessions;
DROP FUNCTION IF EXISTS sessions_first_activity();
ALTER TABLE sessions DROP COLUMN IF EXISTS last_activity_at;
DELETE FROM online_jobs WHERE name LIKE 'sessions\_%';
