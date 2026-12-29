ALTER TABLE oauth_refresh_families DROP COLUMN IF EXISTS issuing_gate;
ALTER TABLE oauth_codes DROP COLUMN IF EXISTS issuing_gate;
DROP TABLE IF EXISTS user_identity_unlinks;
