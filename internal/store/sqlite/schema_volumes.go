package sqlite

// volumesSection: volume, credential and ephemeral volume definitions,
// and dirents (the Path tree).
func volumesSection() schemaPlan {
	return schemaPlan{tables: []string{
		// RFC AH Phase 2a — persistent dynamic volumes. FLAT (tenant_id,
		// name) table, NOT the versioned Def shape: a Volume points at
		// mutable on-disk state outside the def, so there is no version,
		// parent_def_id, content_sha256, or active pointer. definition holds
		// the runtime-derived {"path":..,"mode":..}; the path is always
		// <dynamic_root>/<tenant-segment>/<name> derived by the tool.
		`CREATE TABLE IF NOT EXISTS volume_defs (
			tenant_id   TEXT NOT NULL DEFAULT '',
			name        TEXT NOT NULL,
			definition  TEXT NOT NULL,
			created_at  INTEGER NOT NULL,
			updated_at  INTEGER NOT NULL,
			creator_subject TEXT,
			creator_class   TEXT,
			PRIMARY KEY (tenant_id, name)
		)`,
		// Who created a volume that was deleted with its files left on disk.
		// Mirrors postgres migration 0194.
		`CREATE TABLE IF NOT EXISTS volume_def_leftovers (
			tenant_id       TEXT NOT NULL DEFAULT '',
			name            TEXT NOT NULL,
			creator_subject TEXT,
			creator_class   TEXT,
			PRIMARY KEY (tenant_id, name)
		)`,
		// RFC GW P4 — the egress routes a tenant writes (EgressRouteDef).
		// Flat like volume_defs; methods is a JSON list. Mirrors postgres
		// migration 0137.
		`CREATE TABLE IF NOT EXISTS egress_route_defs (
			tenant_id   TEXT NOT NULL DEFAULT '',
			name        TEXT NOT NULL,
			url         TEXT NOT NULL,
			methods     TEXT NOT NULL,
			credential  TEXT NOT NULL DEFAULT '',
			auth        TEXT NOT NULL DEFAULT '',
			header      TEXT NOT NULL DEFAULT '',
			created_by  TEXT NOT NULL DEFAULT '',
			created_at  INTEGER NOT NULL,
			updated_at  INTEGER NOT NULL,
			PRIMARY KEY (tenant_id, name)
		)`,
		// RFC HE F4 + RFC HS S1 — who a file came from and which run wrote
		// it, bound to its sha256; runtime-written only. uploaded_at is NULL
		// on a file that was not a person's upload. Mirrors postgres
		// migration 0156.
		`CREATE TABLE IF NOT EXISTS file_provenance (
			tenant_id        TEXT NOT NULL DEFAULT '',
			volume           TEXT NOT NULL,
			path             TEXT NOT NULL,
			sha256           TEXT NOT NULL,
			source           TEXT NOT NULL DEFAULT '',
			uploaded_by      TEXT NOT NULL DEFAULT '',
			uploaded_at      INTEGER,
			media_type       TEXT NOT NULL DEFAULT '',
			run_id           TEXT NOT NULL DEFAULT '',
			written_by       TEXT NOT NULL DEFAULT '',
			written_by_run   TEXT NOT NULL DEFAULT '',
			written_by_agent TEXT NOT NULL DEFAULT '',
			created_at       INTEGER NOT NULL,
			-- What generated the file (RFC IT), '' when nothing did. The prompt
			-- and references, and who asked, are apart from the facts so an
			-- erasure clears those alone. Mirrors postgres 0184.
			generated        TEXT NOT NULL DEFAULT '',
			generated_input  TEXT NOT NULL DEFAULT '',
			generated_by     TEXT NOT NULL DEFAULT '',
			PRIMARY KEY (tenant_id, volume, path)
		)`,
		// RFC AR CredentialDef — the secure per-tenant credential store. Flat
		// (tenant_id, scope, scope_id, name) key; definition holds ONLY sealed
		// ciphertext (inline backend, see internal/credential) or an external
		// pointer — never a plaintext secret. scope/scope_id isolate user A's
		// token from user B's. Excluded from snapshots. A row under scope
		// 'system' is a marker v1.119.0 wrote for its boot-time token rewrap
		// (a non-secret note, not ciphertext); nothing reads that scope now.
		`CREATE TABLE IF NOT EXISTS credential_defs (
			tenant_id   TEXT NOT NULL DEFAULT '',
			scope       TEXT NOT NULL,
			scope_id    TEXT NOT NULL DEFAULT '',
			name        TEXT NOT NULL,
			backend     TEXT NOT NULL,
			definition  TEXT NOT NULL,
			expires_at  INTEGER,
			created_at  INTEGER NOT NULL,
			updated_at  INTEGER NOT NULL,
			PRIMARY KEY (tenant_id, scope, scope_id, name)
		)`,
		// RFC AL Path primitive — the dirent (path tree) substrate. Maps a
		// (tenant_id, scope, scope_id, parent_path, name) coordinate to a
		// backing resource (kind + resource_ref json). PK is the full
		// coordinate so each (tenant, scope, scope_id) tree is independent and
		// a name is unique within its parent directory. The composite PK is
		// also the lookup index for resolve/ls; parent_path enables one-level
		// (=) and recursive (prefix) listings.
		`CREATE TABLE IF NOT EXISTS dirents (
			tenant_id    TEXT NOT NULL DEFAULT '',
			scope        TEXT NOT NULL,
			scope_id     TEXT NOT NULL DEFAULT '',
			parent_path  TEXT NOT NULL,
			name         TEXT NOT NULL,
			kind         TEXT NOT NULL,
			resource_ref TEXT NOT NULL,
			created_at   INTEGER NOT NULL,
			updated_at   INTEGER NOT NULL,
			PRIMARY KEY (tenant_id, scope, scope_id, parent_path, name)
		)`,
		// The reverse of a dirent (RFC FQ): which names a document has. An
		// expression index, so no column and no writer has to keep it current;
		// sqlshared.direntDocumentID must spell the expression identically.
		`CREATE INDEX IF NOT EXISTS dirents_document_id ON dirents (tenant_id, scope, scope_id, json_extract(resource_ref, '$.document_id')) WHERE kind = 'document'`,
		// RFC AH Phase 2b — ephemeral (run-tree-scoped) volumes. SEPARATE
		// from volume_defs: PK (root_run_id, name), NOT (tenant_id, name) —
		// two concurrent runs (any tenant) can each own a `work` volume with
		// no clobber. tenant_id is carried for the purge fence; definition is
		// the runtime-derived {"path":..,"mode":..} where path is always
		// <dynamic_root>/_ephemeral/<root_run_id>/<name>. The row backs the
		// inline run-completion purge + the crash-recovery sweeper; the
		// in-memory EphemeralVolumeSet is the resolution source.
		`CREATE TABLE IF NOT EXISTS ephemeral_volume_defs (
			root_run_id TEXT NOT NULL,
			name        TEXT NOT NULL,
			tenant_id   TEXT NOT NULL DEFAULT '',
			definition  TEXT NOT NULL,
			created_at  INTEGER NOT NULL,
			PRIMARY KEY (root_run_id, name)
		)`,
		// RFC GW workspaces: a working directory on one worker, pinned to the
		// run that opened it (owner_run_id), not to its run tree as an
		// ephemeral volume is. The unique (owner_run_id, name) key is also the
		// lookup for the run's own reads and the sweeper's join to runs; the
		// (worker_id, state) and (tenant_id, state) indexes serve the capacity
		// counts and the worker's reconciliation at attach. Mirrors postgres
		// migration 0135.
		`CREATE TABLE IF NOT EXISTS workspaces (
			id             TEXT PRIMARY KEY,
			tenant_id      TEXT NOT NULL DEFAULT '',
			user_id        TEXT NOT NULL DEFAULT '',
			name           TEXT NOT NULL,
			worker_id      TEXT NOT NULL,
			kind           TEXT NOT NULL DEFAULT 'general',
			lifetime       TEXT NOT NULL DEFAULT 'ephemeral',
			engine         TEXT NOT NULL DEFAULT '',
			owner_run_id   TEXT NOT NULL,
			owner_agent_id TEXT NOT NULL DEFAULT '',
			root_run_id    TEXT NOT NULL DEFAULT '',
			state          TEXT NOT NULL,
			shares         TEXT NOT NULL DEFAULT '[]',
			owner_kind     TEXT NOT NULL DEFAULT 'run',
			opened_token   TEXT NOT NULL DEFAULT '',
			last_used_at   INTEGER NOT NULL DEFAULT 0,
			egress         TEXT NOT NULL DEFAULT '[]',
			root           TEXT NOT NULL DEFAULT '',
			git            TEXT NOT NULL DEFAULT '',
			toolchains     TEXT,
			channels       TEXT,
			created_at     INTEGER NOT NULL,
			updated_at     INTEGER NOT NULL,
			UNIQUE (owner_run_id, name)
		)`,
		`CREATE INDEX IF NOT EXISTS workspaces_by_worker ON workspaces (worker_id, state)`,
		`CREATE INDEX IF NOT EXISTS workspaces_by_tenant ON workspaces (tenant_id, state)`,
		// RFC GW P8: how a peer names a shared workspace, <name>@<agent_id>.
		// Mirrors postgres migration 0136.
		`CREATE INDEX IF NOT EXISTS workspaces_by_owner_agent ON workspaces (tenant_id, owner_agent_id, name)`,
		// RFC GW P12: a durable workspace is one per (tenant, user, name).
		// Mirrors postgres migration 0143.
		`CREATE UNIQUE INDEX IF NOT EXISTS workspaces_durable_name ON workspaces (tenant_id, user_id, name) WHERE lifetime = 'durable'`,
		// RFC GW P6 — workspace templates (§5.5): one row per template, its
		// archive under the data directory. scope_id is the author's user id
		// for a user template, '' for a tenant one. Mirrors postgres
		// migration 0142.
		`CREATE TABLE IF NOT EXISTS workspace_templates (
			id          TEXT NOT NULL UNIQUE,
			tenant_id   TEXT NOT NULL DEFAULT '',
			scope       TEXT NOT NULL,
			scope_id    TEXT NOT NULL DEFAULT '',
			name        TEXT NOT NULL,
			toolchains  TEXT NOT NULL DEFAULT '[]',
			engine      TEXT NOT NULL DEFAULT '',
			digest      TEXT NOT NULL,
			bytes       INTEGER NOT NULL,
			author_user TEXT NOT NULL DEFAULT '',
			author_run  TEXT NOT NULL DEFAULT '',
			created_at  INTEGER NOT NULL,
			PRIMARY KEY (tenant_id, scope, scope_id, name)
		)`,
		// RFC GW P9 PR 4: a workspace's exposed ports (§5.3). Who may open
		// one is read from its workspace's row on every request. Mirrors
		// postgres migration 0141. RFC HI P1 (postgres 0148) added the
		// state columns, kept closed rows, and moved the one-page-per-port
		// key to a partial index over live rows (indexesSection), so the
		// table carries no UNIQUE of its own (rebuildWidenedKeys drops the
		// old one). RFC HM P1 (postgres 0153) added fluid_tree, RFC HR P1
		// (postgres 0154) fluid_data, RFC HR P2 (postgres 0155) the feeds
		// and their lease, and RFC HM Amendment 4 (postgres 0159)
		// fluid_design.
		`CREATE TABLE IF NOT EXISTS workspace_exposures (
			id               TEXT PRIMARY KEY,
			tenant_id        TEXT NOT NULL DEFAULT '',
			user_id          TEXT NOT NULL DEFAULT '',
			workspace_id     TEXT NOT NULL,
			port             INTEGER NOT NULL,
			title            TEXT NOT NULL DEFAULT '',
			kind             TEXT NOT NULL DEFAULT 'page',
			created_at       INTEGER NOT NULL,
			last_used_at     INTEGER NOT NULL,
			workspace_name   TEXT NOT NULL DEFAULT '',
			run_id           TEXT NOT NULL DEFAULT '',
			idle_timeout_s   INTEGER,
			lease_expires_at INTEGER,
			closed_at        INTEGER,
			closed_reason    TEXT NOT NULL DEFAULT '',
			fluid_tree       TEXT,
			fluid_data       TEXT,
			fluid_feeds      TEXT,
			feed_lease_holder     TEXT,
			feed_lease_expires_at INTEGER,
			fluid_design     TEXT,
			viewer_lease_expires_at INTEGER,
			shared                  INTEGER NOT NULL DEFAULT 0,
			shared_with_feeds       INTEGER NOT NULL DEFAULT 0,
			persist                 TEXT,
			owner_state             TEXT NOT NULL DEFAULT 'run',
			parked_at               INTEGER,
			presence_events         INTEGER NOT NULL DEFAULT 0
		)`,
		`CREATE INDEX IF NOT EXISTS workspace_exposures_by_workspace ON workspace_exposures (tenant_id, workspace_id)`,
		`CREATE INDEX IF NOT EXISTS workspace_exposures_by_last_used ON workspace_exposures (last_used_at)`,
		// RFC IH P1: a FluidUI surface's members, users and groups of its
		// tenant, each with a role. Deleted with the surface's close.
		// Mirrors postgres migration 0172.
		`CREATE TABLE IF NOT EXISTS workspace_exposure_members (
			tenant_id       TEXT NOT NULL DEFAULT '',
			exposure_id     TEXT NOT NULL,
			kind            TEXT NOT NULL,
			member_id       TEXT NOT NULL,
			role            TEXT NOT NULL,
			granted_by_kind TEXT NOT NULL DEFAULT '',
			granted_by      TEXT NOT NULL DEFAULT '',
			created_at      INTEGER NOT NULL,
			expires_at      INTEGER,
			PRIMARY KEY (tenant_id, exposure_id, kind, member_id)
		)`,
		`CREATE INDEX IF NOT EXISTS workspace_exposure_members_by_member ON workspace_exposure_members (tenant_id, kind, member_id)`,
		// RFC IH P3: who has a shared surface's page open, one row per open
		// stream and one (stream '') per person's last_seen. Deleted with
		// the surface's close. Mirrors postgres migration 0177.
		`CREATE TABLE IF NOT EXISTS workspace_exposure_presence (
			tenant_id   TEXT    NOT NULL DEFAULT '',
			exposure_id TEXT    NOT NULL,
			subject     TEXT    NOT NULL,
			stream      TEXT    NOT NULL DEFAULT '',
			role        TEXT    NOT NULL DEFAULT '',
			seen_at     INTEGER NOT NULL,
			PRIMARY KEY (tenant_id, exposure_id, subject, stream)
		)`,
		// RFC IH P4a: the pictures and component scripts a persistent
		// surface's tree named, copied at its park so a parked page reads no
		// workspace (D24). Deleted with the surface's close and its
		// workspace's row. Mirrors postgres migration 0173.
		`CREATE TABLE IF NOT EXISTS workspace_exposure_assets (
			tenant_id   TEXT    NOT NULL DEFAULT '',
			exposure_id TEXT    NOT NULL,
			path        TEXT    NOT NULL,
			sha256      TEXT    NOT NULL,
			media_type  TEXT    NOT NULL,
			size        INTEGER NOT NULL,
			bytes       BLOB    NOT NULL,
			PRIMARY KEY (tenant_id, exposure_id, path)
		)`,
		// RFC IH P4a: each deletion of a user row, so a persistent surface
		// whose owner was deleted closes (owner_gone). Mirrors postgres
		// migration 0173.
		`CREATE TABLE IF NOT EXISTS user_deletions (
			tenant_id  TEXT    NOT NULL DEFAULT '',
			subject    TEXT    NOT NULL,
			deleted_at INTEGER NOT NULL,
			PRIMARY KEY (tenant_id, subject, deleted_at)
		)`,
	}, fixups: []string{
		// RFC IH P4a: a user erased before user_deletions existed has a
		// tombstone and no mark; each gets one at its erasure's time.
		// Idempotent, so it replays every open. Mirrors postgres 0173.
		`INSERT OR IGNORE INTO user_deletions (tenant_id, subject, deleted_at)
			SELECT tenant_id, subject, erased_at FROM users WHERE erased_at IS NOT NULL`,
	}}
}

// operatorTokensSection: the operator token definitions.
func operatorTokensSection() schemaPlan {
	return schemaPlan{tables: []string{
		// RFC L OSS multi-tenant authorization — bearer tokens bound to
		// an authoritative principal (tenant_id + subject + allowed_scopes).
		// NOT versioned/forkable: no version, no active pointer, no parent.
		// Rotation via rotated_from; validity via retired_at (NULL or
		// future = valid). token_hash = SHA-256(pepper‖token); plaintext
		// never stored. See internal/store/postgres/migrations/
		// 0035_operator_token_defs.up.sql for the full rationale.
		`CREATE TABLE IF NOT EXISTS operator_token_defs (
			def_id               TEXT    PRIMARY KEY,
			name                 TEXT    NOT NULL,
			tenant_id            TEXT    NOT NULL,
			subject              TEXT    NOT NULL,
			token_hash           TEXT    NOT NULL,
			allowed_scopes       TEXT    NOT NULL,
			created_at           INTEGER NOT NULL,
			created_by_agent_id  TEXT,
			created_by_run_id    TEXT,
			rotated_from         TEXT    REFERENCES operator_token_defs(def_id),
			retired_at           INTEGER,
			UNIQUE(token_hash)
		)`,
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_operator_token_hash ON operator_token_defs(token_hash)`,
		`CREATE INDEX IF NOT EXISTS operator_token_defs_by_name ON operator_token_defs(name, created_at DESC)`,
	}}
}
