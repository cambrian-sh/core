-- cambrian:not-destructive: widens the action_records state CHECK; no row is changed or removed
-- 0088_action_record_lifecycle.sql — the extended action lifecycle (ADR-0169 D5,
-- which amends ADR-0154 D3; ENG-2528).
--
-- Widens the state CHECK of 0046 to the D5 set: rejected, expired and cancelled
-- before dispatch; failed and ambiguous after it (they replace "a failed or
-- ambiguous dispatch stays dispatched"); reconciling; applied_with_changes and
-- partially_applied after acceptance; compensation_needed and superseded after an
-- applied action. Every 0046 state stays valid, so existing rows read unchanged,
-- and an older binary never writes a new state. The key, one row per action and
-- forward-only movement (checked by the adapter) are unchanged.
--
-- The constraint is the one 0046 declared inline (Postgres names it
-- action_records_state_check).
--
-- Rollback: once no row holds a new state, re-add the 0046 constraint:
--   ALTER TABLE action_records DROP CONSTRAINT action_records_state_check;
--   ALTER TABLE action_records ADD CONSTRAINT action_records_state_check
--     CHECK (state IN ('proposed','approved','dispatched','accepted','confirmed','not_confirmed'));

ALTER TABLE action_records DROP CONSTRAINT IF EXISTS action_records_state_check;
ALTER TABLE action_records ADD CONSTRAINT action_records_state_check
    CHECK (state IN ('proposed','approved','rejected','expired','cancelled','dispatched','failed','ambiguous',
                     'reconciling','accepted','confirmed','applied_with_changes','partially_applied','not_confirmed',
                     'compensation_needed','superseded'));
