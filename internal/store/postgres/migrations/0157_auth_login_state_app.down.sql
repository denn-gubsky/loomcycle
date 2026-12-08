-- 0157_auth_login_state_app.down.sql — drop the app request of an app sign-in's login state.

ALTER TABLE auth_login_states DROP COLUMN IF EXISTS app_state;
ALTER TABLE auth_login_states DROP COLUMN IF EXISTS app_code_challenge;
ALTER TABLE auth_login_states DROP COLUMN IF EXISTS app_redirect_uri;
ALTER TABLE auth_login_states DROP COLUMN IF EXISTS app_client_id;
