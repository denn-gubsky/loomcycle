package sqlite

// sessionActivitySection: when something last happened in a chat (RFC JM phase
// 5). Mirrors postgres 0205, where the rules are explained.
func sessionActivitySection() schemaPlan {
	return schemaPlan{columns: []string{
		`ALTER TABLE sessions ADD COLUMN last_activity_at INTEGER`,
	}, indexes: []string{
		// The triggers are in this pass because a rebuilt table loses them as it
		// loses its indexes. The fill does nothing after the first boot.
		`UPDATE sessions SET last_activity_at = COALESCE(
			(SELECT MAX(MAX(r.started_at, COALESCE(r.completed_at, 0))) FROM runs r WHERE r.session_id = sessions.id), created_at)
		  WHERE last_activity_at IS NULL`,
		`CREATE TRIGGER IF NOT EXISTS sessions_first_activity AFTER INSERT ON sessions WHEN NEW.last_activity_at IS NULL
		BEGIN
			UPDATE sessions SET last_activity_at = created_at WHERE id = NEW.id;
		END`,
		`CREATE TRIGGER IF NOT EXISTS runs_session_activity_insert AFTER INSERT ON runs
		BEGIN
			UPDATE sessions SET last_activity_at = MAX(NEW.started_at, COALESCE(NEW.completed_at, 0))
			 WHERE id = NEW.session_id AND last_activity_at < MAX(NEW.started_at, COALESCE(NEW.completed_at, 0));
		END`,
		`CREATE TRIGGER IF NOT EXISTS runs_session_activity_update AFTER UPDATE OF started_at, completed_at ON runs
		BEGIN
			UPDATE sessions SET last_activity_at = CASE
				WHEN MAX(NEW.started_at, COALESCE(NEW.completed_at, 0)) < MAX(OLD.started_at, COALESCE(OLD.completed_at, 0))
				THEN (SELECT MAX(MAX(r.started_at, COALESCE(r.completed_at, 0))) FROM runs r WHERE r.session_id = NEW.session_id)
				ELSE MAX(last_activity_at, MAX(NEW.started_at, COALESCE(NEW.completed_at, 0))) END
			 WHERE id = NEW.session_id;
		END`,
		`CREATE INDEX IF NOT EXISTS sessions_by_user_activity ON sessions(tenant_id, user_id, pinned DESC, last_activity_at DESC, id DESC)`,
		`CREATE INDEX IF NOT EXISTS sessions_by_tenant_activity ON sessions(tenant_id, pinned DESC, last_activity_at DESC, id DESC)`,
		`CREATE INDEX IF NOT EXISTS sessions_by_activity ON sessions(pinned DESC, last_activity_at DESC, id DESC)`,
	}}
}
