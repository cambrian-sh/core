-- 0084_ledger_dataset_model_kinds.sql — the run ledger records datasets and model
-- versions (ADR-0165 D2, D6, D11; T-20261120-m4-t2-core-ledger-kinds-dataset-part-dataset).
-- cambrian:not-destructive: widens the kind CHECK by three values; no row is changed.
-- Existing rows are unaffected, and an older binary never writes the new kinds.
--
--   dataset_part      one Parquet part (at most 100 MiB) of a dataset snapshot
--   dataset_manifest  a snapshot's manifest: content hash, part list, inputs
--   model_version     one registered model version
--
-- Rollback: DELETE FROM ledger_entries WHERE kind IN ('dataset_part','dataset_manifest','model_version');
-- then re-add the 0044 constraint without them.

ALTER TABLE ledger_entries DROP CONSTRAINT IF EXISTS ledger_entries_kind_check;
ALTER TABLE ledger_entries ADD CONSTRAINT ledger_entries_kind_check
    CHECK (kind IN ('tool_result','step_output','computed','artifact','scratch','composition','subtask',
                    'dataset_part','dataset_manifest','model_version'));
