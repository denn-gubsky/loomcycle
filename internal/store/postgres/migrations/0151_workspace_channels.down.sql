-- 0150_workspace_channels.down.sql — drop RFC HL's channels column: no
-- workspace has a declaration any more.
ALTER TABLE workspaces DROP COLUMN IF EXISTS channels;
