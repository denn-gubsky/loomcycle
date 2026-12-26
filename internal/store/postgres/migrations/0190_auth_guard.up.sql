-- 0190_auth_guard.up.sql — what the auth guard detects (RFC JB P3).
--
-- source is a keyed hash of a client address, fingerprint one of a wrong
-- credential; neither value is stored. The unix epoch in a time column means
-- "none". At most one attack per target runs, which is also what makes one
-- replica announce it. Mirrors the SQLite schema.
CREATE TABLE IF NOT EXISTS auth_guard_guesses (
	target      TEXT NOT NULL,
	source      TEXT NOT NULL,
	fingerprint TEXT NOT NULL,
	seen_at     TIMESTAMPTZ NOT NULL,
	PRIMARY KEY (target, source, fingerprint)
);

CREATE INDEX IF NOT EXISTS auth_guard_guesses_by_target ON auth_guard_guesses(target, seen_at);

CREATE INDEX IF NOT EXISTS auth_guard_guesses_by_source ON auth_guard_guesses(source, seen_at);

CREATE TABLE IF NOT EXISTS auth_guard_sources (
	source       TEXT PRIMARY KEY,
	known_until  TIMESTAMPTZ NOT NULL,
	caught_at    TIMESTAMPTZ NOT NULL,
	caught_until TIMESTAMPTZ NOT NULL,
	target       TEXT NOT NULL DEFAULT '',
	credentials  INTEGER NOT NULL DEFAULT 0,
	real_at      TIMESTAMPTZ NOT NULL
);

CREATE INDEX IF NOT EXISTS auth_guard_sources_by_caught ON auth_guard_sources(caught_at);

CREATE TABLE IF NOT EXISTS auth_guard_attacks (
	attack_id          TEXT PRIMARY KEY,
	target             TEXT NOT NULL,
	running            INTEGER NOT NULL,
	started_at         TIMESTAMPTZ NOT NULL,
	active_at          TIMESTAMPTZ NOT NULL,
	ended_at           TIMESTAMPTZ NOT NULL,
	surfaces           TEXT NOT NULL DEFAULT '',
	credentials        INTEGER NOT NULL DEFAULT 0,
	sources            INTEGER NOT NULL DEFAULT 0,
	guesses            BIGINT NOT NULL DEFAULT 0,
	would_refuse       BIGINT NOT NULL DEFAULT 0,
	would_refuse_right BIGINT NOT NULL DEFAULT 0
);

CREATE UNIQUE INDEX IF NOT EXISTS auth_guard_attacks_one_running ON auth_guard_attacks(target) WHERE running = 1;

CREATE INDEX IF NOT EXISTS auth_guard_attacks_by_ended ON auth_guard_attacks(target, ended_at);

CREATE TABLE IF NOT EXISTS auth_guard_alarms (
	alarm_id   TEXT PRIMARY KEY,
	kind       TEXT NOT NULL,
	attack_id  TEXT NOT NULL DEFAULT '',
	source     TEXT NOT NULL DEFAULT '',
	target     TEXT NOT NULL DEFAULT '',
	account    TEXT NOT NULL DEFAULT '',
	created_at TIMESTAMPTZ NOT NULL,
	seen_at    TIMESTAMPTZ NOT NULL,
	seen_by    TEXT NOT NULL DEFAULT ''
);
