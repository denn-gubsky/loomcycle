ALTER TABLE oauth_refresh_families DROP COLUMN IF EXISTS oidc_scope;
ALTER TABLE oauth_codes DROP COLUMN IF EXISTS nonce;
ALTER TABLE oauth_codes DROP COLUMN IF EXISTS oidc_scope;
DROP TABLE IF EXISTS oidc_signing_keys;
