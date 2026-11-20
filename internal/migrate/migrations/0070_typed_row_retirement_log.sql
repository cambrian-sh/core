-- 0070_typed_row_retirement_log.sql — the append-only retirement log (ADR-0161 D5, D11;
-- ENG-2322, M1-T3).
-- cambrian:not-destructive: adds a log table and copies existing retirements into it; no existing row is changed or dropped.
-- ADDITIVE. Rollback: DROP TABLE typed_row_retirement_log; DROP FUNCTION typed_row_retirement_log_append_only();
--
-- typed_row_retirements (0037) keeps ONE row per (namespace, source_ref): a re-retire after
-- a reinstatement overwrote retired_at, so the first retirement interval was lost and no
-- read could say whether a row counted at an earlier time (review F1). From here on every
-- retire and reinstate is an entry in typed_row_retirement_log, appended by the same
-- statement that changes typed_row_retirements (PgEventStore.RetireRows / ReinstateRows).
-- typed_row_retirements stays as the current state derived from the log, so the counted-read
-- predicate (objects.NotRetired) is still one primary-key lookup.
--
-- A row counts at time T in the observed view when no retirement interval covers T: the
-- latest log entry for its ref at or before T is not a 'retire' (objects.NotRetiredAt).
-- Intervals are [retire.at, reinstate.at).
--
-- Entries are never updated (a trigger refuses it). Deleting is left to the ADR-0137 erasure
-- cascade (ADR-0161 D12, M1-T12), which removes a ref's entries with its rows.
--
-- Existing retirements become log entries (D11): a 'retire' at retired_at and, where
-- reinstated_at is set, a 'reinstate' at reinstated_at. Intervals 0037 already overwrote
-- cannot be recovered; the log starts from what the table still holds. The copy is guarded
-- by NOT EXISTS, so re-running this file adds nothing. An older binary writing after this
-- migration would change typed_row_retirements without a log entry; kernels are not run
-- side by side across this version.

CREATE TABLE IF NOT EXISTS typed_row_retirement_log (
	id           BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
	namespace_id TEXT        NOT NULL DEFAULT 'default',
	source_ref   TEXT        NOT NULL CHECK (source_ref <> ''),
	kind         TEXT        NOT NULL CHECK (kind IN ('retire', 'reinstate')),
	-- The retirement's reason ('superseded' | 'source_deleted', checked by the domain) and
	-- what retired it; a 'reinstate' entry carries those of the retirement it ends.
	reason       TEXT        NOT NULL DEFAULT '',
	retired_by   TEXT        NOT NULL DEFAULT '',
	at           TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- The history index ADR-0161 D6 names: retirement log (source_ref, at). id breaks ties
-- between a retire and a reinstate stamped at one instant (one transaction's now()).
CREATE INDEX IF NOT EXISTS typed_row_retirement_log_ref_at
	ON typed_row_retirement_log (namespace_id, source_ref, at, id);

CREATE OR REPLACE FUNCTION typed_row_retirement_log_append_only() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
	RAISE EXCEPTION 'typed_row_retirement_log is append-only (ADR-0161 D5): append a new entry instead of updating one';
END;
$$;

DROP TRIGGER IF EXISTS typed_row_retirement_log_no_update ON typed_row_retirement_log;
CREATE TRIGGER typed_row_retirement_log_no_update
	BEFORE UPDATE ON typed_row_retirement_log
	FOR EACH ROW EXECUTE FUNCTION typed_row_retirement_log_append_only();

INSERT INTO typed_row_retirement_log (namespace_id, source_ref, kind, reason, retired_by, at)
SELECT r.namespace_id, r.source_ref, 'retire', r.reason, r.retired_by, r.retired_at
FROM typed_row_retirements r
WHERE NOT EXISTS (SELECT 1 FROM typed_row_retirement_log l
	WHERE l.namespace_id = r.namespace_id AND l.source_ref = r.source_ref AND l.kind = 'retire'
	  AND l.at = r.retired_at);

INSERT INTO typed_row_retirement_log (namespace_id, source_ref, kind, reason, retired_by, at)
SELECT r.namespace_id, r.source_ref, 'reinstate', r.reason, r.retired_by, r.reinstated_at
FROM typed_row_retirements r
WHERE r.reinstated_at IS NOT NULL
  AND NOT EXISTS (SELECT 1 FROM typed_row_retirement_log l
	WHERE l.namespace_id = r.namespace_id AND l.source_ref = r.source_ref AND l.kind = 'reinstate'
	  AND l.at = r.reinstated_at);
