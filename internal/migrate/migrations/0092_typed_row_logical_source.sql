-- 0092_typed_row_logical_source.sql — every typed row records the connected source it came from
-- (ENG-2651, owner decision 2026-11-22: option a on ENG-2644).
-- cambrian:not-destructive: adds one nullable column to observations and events and fills it where NULL from the row's own evidence; no stored value is changed or dropped.
-- ADDITIVE: an older binary neither writes nor reads the column (it leaves new rows NULL, which
-- readers treat as "source unknown").
--
-- The trust rule for an agent's proposed action (ADR-0169 D8, ENG-2627) needs the connected
-- source behind each company record the kernel hands an agent. The source is the evidence's
-- source_id (`ingress:<ingress>`), the value the ontology change outbox stores as
-- logical_source (0087). Until now a typed row reached it only through evidence_id, and an
-- erased evidence row took it along.
--
--   logical_source  the evidence's source_id, copied at insert by the typed-row writers
--                   (postgres.logicalSourceExpr, beside learned_at). Kernel-derived: never a
--                   value the writer supplies, so a mapping cannot claim another source.
--                   NULL for a row with no evidence (and for rows an older binary writes),
--                   which every reader reports as an unknown source (fail closed).
--
-- The fill below sets it for every existing row whose evidence is still there. One pass in this
-- file's transaction; a row whose evidence is gone stays NULL.
--
-- Rollback: ALTER TABLE observations DROP COLUMN logical_source;
--   ALTER TABLE events DROP COLUMN logical_source;

ALTER TABLE observations ADD COLUMN IF NOT EXISTS logical_source TEXT;
ALTER TABLE events ADD COLUMN IF NOT EXISTS logical_source TEXT;

UPDATE observations o SET logical_source = e.source_id
	FROM evidence e
	WHERE o.logical_source IS NULL AND o.evidence_id IS NOT NULL AND e.id = o.evidence_id;

UPDATE events ev SET logical_source = e.source_id
	FROM evidence e
	WHERE ev.logical_source IS NULL AND ev.evidence_id IS NOT NULL AND e.id = ev.evidence_id;
