-- 0188_runs_walk_labels.up.sql — a team walk's own run, marked and labelled.
--
-- walk_team is the team whose walk this run IS; NULL for every other run, a
-- walk's members included. Until now such a run was known only by its agent id,
-- "team:<name>". walk_labels is the walk's labels as a JSON object, NULL when it
-- has none; its members carry them in parent_context only. Both are written in
-- the run's INSERT. A listing of walks filters on them.
ALTER TABLE runs ADD COLUMN IF NOT EXISTS walk_team TEXT;
ALTER TABLE runs ADD COLUMN IF NOT EXISTS walk_labels JSONB;

-- An agent id sent by a caller cannot hold a colon, so the prefix names a
-- walk's own run and nothing else.
UPDATE runs SET walk_team = substr(agent_id, 6)
 WHERE walk_team IS NULL AND agent_id LIKE 'team:_%';

-- A tenant's walks, newest first.
CREATE INDEX IF NOT EXISTS runs_walks ON runs (tenant_id, started_at DESC, id DESC) WHERE walk_team IS NOT NULL;
-- The walks with given labels. Small: only labelled walks are in it.
CREATE INDEX IF NOT EXISTS runs_walk_labels ON runs USING GIN (walk_labels jsonb_path_ops) WHERE walk_labels IS NOT NULL;
