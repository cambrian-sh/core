-- 0098_ledger_egress_refused.sql — the egress refusals of a tool call, kept with its
-- run-ledger entry (CAMBR-DF94, ENGINE-REQ-32).
-- ADDITIVE: one nullable column; older binaries neither write nor read it.
-- cambrian:not-destructive: adds a column, deletes and rewrites nothing.
--
--   egress_refused   NULL when the egress proxy refused nothing while the call ran;
--                    else a JSON array of {server, target, reason, at}: each
--                    connection the proxy refused for the call's server while the
--                    call was open (owner decision on question CAMBR-QN21).
--
-- Rollback: ALTER TABLE ledger_entries DROP COLUMN egress_refused;

ALTER TABLE ledger_entries ADD COLUMN IF NOT EXISTS egress_refused JSONB;
