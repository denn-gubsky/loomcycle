-- 0157_auth_login_state_app.up.sql — an app sign-in started at the OAuth
-- authorize endpoint with a gate hint (purpose 'app'). The login state carries
-- the app request authorize validated: the client id, the redirect URI rebuilt
-- from the client's registration, the PKCE challenge and the app's state, so
-- the gate's callback can issue the app's code without any of it riding in a
-- URL through the provider. '' on every other row.

ALTER TABLE auth_login_states ADD COLUMN IF NOT EXISTS app_client_id      TEXT NOT NULL DEFAULT '';
ALTER TABLE auth_login_states ADD COLUMN IF NOT EXISTS app_redirect_uri   TEXT NOT NULL DEFAULT '';
ALTER TABLE auth_login_states ADD COLUMN IF NOT EXISTS app_code_challenge TEXT NOT NULL DEFAULT '';
ALTER TABLE auth_login_states ADD COLUMN IF NOT EXISTS app_state          TEXT NOT NULL DEFAULT '';
