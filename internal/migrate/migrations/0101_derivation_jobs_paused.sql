-- 0101_derivation_jobs_paused.sql — a derivation job can wait on a spend budget
-- (CAMBR-FT123, ADR-2112, owner decisions CAMBR-QN43 and CAMBR-QN49).
--
-- When a job's model call is refused by a spend budget (most often the kernel's own,
-- "system:kernel"), the journal pauses the job instead of counting a failed attempt:
-- paused_at is set, next_attempt_at is the end of the budget's period, and the
-- recovery loop runs it again then, or at once when an operator raises the limit.
-- NULL means not paused. Any reschedule, claim or re-ingest clears it.
--
-- ADDITIVE: one nullable column; older binaries neither read nor write it.
-- cambrian:not-destructive: adds a nullable column, deletes and rewrites nothing.
--
-- Rollback: ALTER TABLE derivation_jobs DROP COLUMN paused_at;

ALTER TABLE derivation_jobs ADD COLUMN IF NOT EXISTS paused_at TIMESTAMPTZ;
