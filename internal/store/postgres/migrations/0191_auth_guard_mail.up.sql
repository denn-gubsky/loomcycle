-- What became of an auth guard alarm's email (RFC JB 8.1). mail_id names the
-- email that carried it: the limit of six an hour counts them. Mirrored by
-- sqlite's authGuardSection.
ALTER TABLE auth_guard_alarms
	ADD COLUMN IF NOT EXISTS mail_state TEXT NOT NULL DEFAULT '',
	ADD COLUMN IF NOT EXISTS mail_id    TEXT NOT NULL DEFAULT '',
	ADD COLUMN IF NOT EXISTS mail_at    TIMESTAMPTZ NOT NULL DEFAULT 'epoch',
	ADD COLUMN IF NOT EXISTS mail_error TEXT NOT NULL DEFAULT '';
