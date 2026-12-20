-- 0181_interrupts_recommended.up.sql — RFC IQ P1: how much the agent
-- recommends each option of its question.
--
-- A JSON object from an option's text to a level above 0.0 up to 1.0. NULL,
-- no levels, for every row before and for a question that gives none, so it
-- is drawn as it was. Display only. Mirrors the SQLite column pass.
ALTER TABLE interrupts ADD COLUMN IF NOT EXISTS recommended JSONB;
