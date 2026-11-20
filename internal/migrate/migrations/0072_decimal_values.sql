-- 0072_decimal_values.sql — the decimal value type (ADR-0161 D2 [F11]; ENG-2323, M1-T5).
-- cambrian:not-destructive: adds a nullable column to two tables and widens their exactly-one-value checks; no row is changed or dropped.
-- ADDITIVE: an older binary neither writes nor reads value_decimal; every existing row has it
-- NULL, so the widened check holds for it exactly as the old one did.
--
-- A float64 cannot hold money exactly (0.1 + 0.2 != 0.3). A "decimal" value is stored in
-- NUMERIC (arbitrary precision, scale kept: 15.50 stays 15.50) and summed exactly by
-- Postgres. Typed rows keep exactly one value column set; the check now counts five.
-- Object tables get their NUMERIC column from the DDL generator (internal/objects).

ALTER TABLE statement_values ADD COLUMN IF NOT EXISTS value_decimal NUMERIC;
ALTER TABLE statement_values DROP CONSTRAINT IF EXISTS statement_values_exactly_one;
ALTER TABLE statement_values ADD CONSTRAINT statement_values_exactly_one
	CHECK (num_nonnulls(value_date, value_number, value_text, value_entity_id, value_decimal) = 1);

ALTER TABLE observations ADD COLUMN IF NOT EXISTS value_decimal NUMERIC;
ALTER TABLE observations DROP CONSTRAINT IF EXISTS observations_exactly_one_value;
ALTER TABLE observations ADD CONSTRAINT observations_exactly_one_value
	CHECK (num_nonnulls(value_date, value_number, value_text, value_entity_id, value_decimal) = 1);
