ALTER TABLE auth_guard_alarms
	DROP COLUMN IF EXISTS mail_state,
	DROP COLUMN IF EXISTS mail_id,
	DROP COLUMN IF EXISTS mail_at,
	DROP COLUMN IF EXISTS mail_error;
