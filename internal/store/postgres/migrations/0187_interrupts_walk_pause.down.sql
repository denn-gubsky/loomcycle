-- 0187_interrupts_walk_pause.down.sql — drop the walk_pause column: a walk's
-- pause is its question's text again.
ALTER TABLE interrupts DROP COLUMN IF EXISTS walk_pause;
