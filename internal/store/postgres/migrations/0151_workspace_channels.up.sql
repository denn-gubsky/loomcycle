-- 0150_workspace_channels.up.sql — RFC HL P2 (D5): the channels a workspace
-- declared for its application.
--
-- channels is a JSON object, name to declaration, each stored as
-- _ws/<workspace id>/<name>. NULL is none declared, as for every row before.
-- Mirrors the SQLite volumes section and column pass.
ALTER TABLE workspaces ADD COLUMN IF NOT EXISTS channels TEXT;
