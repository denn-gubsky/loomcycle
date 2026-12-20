-- 0181_interrupts_recommended.down.sql — drop RFC IQ P1's recommended column:
-- questions show no recommendation again.
ALTER TABLE interrupts DROP COLUMN IF EXISTS recommended;
