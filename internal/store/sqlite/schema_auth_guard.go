package sqlite

// authGuardSection: what the auth guard detects (RFC JB P3). Mirrors postgres
// migration 0190 (see its comment for the design).
func authGuardSection() schemaPlan {
	return schemaPlan{tables: []string{
		`CREATE TABLE IF NOT EXISTS auth_guard_guesses (
			target      TEXT NOT NULL,
			source      TEXT NOT NULL,
			fingerprint TEXT NOT NULL,
			seen_at     INTEGER NOT NULL,
			PRIMARY KEY (target, source, fingerprint)
		)`,
		`CREATE INDEX IF NOT EXISTS auth_guard_guesses_by_target ON auth_guard_guesses(target, seen_at)`,
		`CREATE INDEX IF NOT EXISTS auth_guard_guesses_by_source ON auth_guard_guesses(source, seen_at)`,
		`CREATE TABLE IF NOT EXISTS auth_guard_sources (
			source       TEXT PRIMARY KEY,
			known_until  INTEGER NOT NULL,
			caught_at    INTEGER NOT NULL,
			caught_until INTEGER NOT NULL,
			target       TEXT NOT NULL DEFAULT '',
			credentials  INTEGER NOT NULL DEFAULT 0,
			real_at      INTEGER NOT NULL
		)`,
		`CREATE INDEX IF NOT EXISTS auth_guard_sources_by_caught ON auth_guard_sources(caught_at)`,
		`CREATE TABLE IF NOT EXISTS auth_guard_attacks (
			attack_id          TEXT PRIMARY KEY,
			target             TEXT NOT NULL,
			running            INTEGER NOT NULL,
			started_at         INTEGER NOT NULL,
			active_at          INTEGER NOT NULL,
			ended_at           INTEGER NOT NULL,
			surfaces           TEXT NOT NULL DEFAULT '',
			credentials        INTEGER NOT NULL DEFAULT 0,
			sources            INTEGER NOT NULL DEFAULT 0,
			guesses            BIGINT NOT NULL DEFAULT 0,
			would_refuse       BIGINT NOT NULL DEFAULT 0,
			would_refuse_right BIGINT NOT NULL DEFAULT 0
		)`,
		`CREATE UNIQUE INDEX IF NOT EXISTS auth_guard_attacks_one_running ON auth_guard_attacks(target) WHERE running = 1`,
		`CREATE INDEX IF NOT EXISTS auth_guard_attacks_by_ended ON auth_guard_attacks(target, ended_at)`,
		`CREATE TABLE IF NOT EXISTS auth_guard_alarms (
			alarm_id   TEXT PRIMARY KEY,
			kind       TEXT NOT NULL,
			attack_id  TEXT NOT NULL DEFAULT '',
			source     TEXT NOT NULL DEFAULT '',
			target     TEXT NOT NULL DEFAULT '',
			account    TEXT NOT NULL DEFAULT '',
			created_at INTEGER NOT NULL,
			seen_at    INTEGER NOT NULL,
			seen_by    TEXT NOT NULL DEFAULT ''
		)`,
	}, columns: []string{
		// What became of an alarm's email (RFC JB §8.1); mail_id names the
		// email that carried it. Mirrors postgres 0191.
		`ALTER TABLE auth_guard_alarms ADD COLUMN mail_state TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE auth_guard_alarms ADD COLUMN mail_id TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE auth_guard_alarms ADD COLUMN mail_at INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE auth_guard_alarms ADD COLUMN mail_error TEXT NOT NULL DEFAULT ''`,
	}}
}
