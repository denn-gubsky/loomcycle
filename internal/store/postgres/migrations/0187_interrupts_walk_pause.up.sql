-- 0187_interrupts_walk_pause.up.sql — what a team walk's pause is about, as
-- data beside its question.
--
-- A JSON object (store.WalkPause). NULL for every row before and for a question
-- no walk asked. TEXT, not JSONB: it quotes untrusted prompts, and JSONB refuses
-- an escaped NUL in them. Nothing queries inside it. Mirrors the SQLite column
-- pass.
ALTER TABLE interrupts ADD COLUMN IF NOT EXISTS walk_pause TEXT;
