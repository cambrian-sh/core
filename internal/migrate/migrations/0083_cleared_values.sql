-- 0083_cleared_values.sql — typed absence: a value cleared at the source (ADR-0161 revision 5, D5; ENG-2424).
-- cambrian:not-destructive: widens the observations exactly-one-value check; no row is changed or dropped.
-- ADDITIVE: an older binary never writes value_type 'cleared'; every existing row has exactly one value
-- column set, so the widened check holds for it exactly as the old one did.
--
-- A field emptied at the source is written as an observation of value_type 'cleared' with NO value
-- column, so the source's previous value stops being current (internal/objects Current). Any other row
-- keeps exactly one value column; a cleared row may carry none.

ALTER TABLE observations DROP CONSTRAINT IF EXISTS observations_exactly_one_value;
ALTER TABLE observations ADD CONSTRAINT observations_exactly_one_value
	CHECK (CASE WHEN value_type = 'cleared'
		THEN num_nonnulls(value_date, value_number, value_text, value_entity_id, value_decimal) = 0
		ELSE num_nonnulls(value_date, value_number, value_text, value_entity_id, value_decimal) = 1 END);
