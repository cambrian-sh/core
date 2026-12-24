-- 0100_llm_spend_by_day.sql — the money each principal spent on model calls, by UTC
-- day, and the calls a spend budget refused (CAMBR-DF197, ADR-2112, ENGINE-REQ-36).
-- ADDITIVE: one new table; older binaries neither write nor read it.
-- cambrian:not-destructive: creates a table, deletes and rewrites nothing.
--
--   principal   the principal as "<kind>:<id>" ("user:alice", "system:kernel")
--   day         the UTC day of the calls
--   spent_usd   the summed cost of the day's finished calls, from the price list
--   refusals    the day's calls a spend budget refused before they started
--
-- A month's spend is the sum of its days, so this one table serves day and month
-- budgets. The kernel writes it only while execution.llm.spend_budgets is set.
--
-- Rollback: DROP TABLE llm_spend_by_day;

CREATE TABLE IF NOT EXISTS llm_spend_by_day (
    principal  TEXT             NOT NULL,
    day        DATE             NOT NULL,
    spent_usd  DOUBLE PRECISION NOT NULL DEFAULT 0,
    refusals   INTEGER          NOT NULL DEFAULT 0,
    updated_at TIMESTAMPTZ      NOT NULL DEFAULT now(),
    PRIMARY KEY (principal, day)
);
