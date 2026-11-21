-- cambrian:not-destructive: adds two nullable columns and a new table; no row is changed or removed
-- 0090_action_authority.sql — authority for operations-brain actions (ADR-0169
-- D3, D13; ENG-2529): the approval-binding and mandate fields on the existing
-- hub tables, and the reservations of standing authorizations.
--
--   approvals.binding            JSON of domain.ApprovalBinding, or NULL: what a
--                                per-action approval authorizes (payload hash,
--                                target record and version, policy version, cost,
--                                validity). NULL for every other approval.
--   standing_approvals.mandate   JSON of domain.ActionMandate, or NULL: the
--                                business mandate of a standing authorization.
--   standing_reservations        one row per (mandate, action key): an action
--                                reserved under a mandate, with the mandate version
--                                it ran under and its cost. The primary key makes a
--                                retry of the same logical action reserve once; the
--                                adapter reserves under a row lock on the mandate,
--                                which revocation also takes, so no reservation is
--                                made after a revocation commits.
--
-- Older binaries ignore the new columns and the table.
--
-- Rollback: DROP TABLE standing_reservations;
--   ALTER TABLE standing_approvals DROP COLUMN mandate;
--   ALTER TABLE approvals DROP COLUMN binding;

ALTER TABLE approvals ADD COLUMN IF NOT EXISTS binding JSONB;
ALTER TABLE standing_approvals ADD COLUMN IF NOT EXISTS mandate JSONB;

CREATE TABLE IF NOT EXISTS standing_reservations (
    standing_id     TEXT NOT NULL REFERENCES standing_approvals (id),
    action_key      TEXT NOT NULL CHECK (action_key <> ''),
    mandate_version INTEGER NOT NULL,
    cost            DOUBLE PRECISION NOT NULL DEFAULT 0,
    currency        TEXT NOT NULL DEFAULT '',
    reserved_at     TIMESTAMPTZ NOT NULL,
    preconditions   JSONB NOT NULL DEFAULT '[]'::jsonb,
    PRIMARY KEY (standing_id, action_key)
);
CREATE INDEX IF NOT EXISTS idx_standing_reservations_time ON standing_reservations (standing_id, reserved_at);
