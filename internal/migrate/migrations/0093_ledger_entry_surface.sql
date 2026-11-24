-- 0093_ledger_entry_surface.sql — the surface a ledger entry's call came in
-- through (ENG-2827).
-- ADDITIVE: one column with a default; older binaries ignore it.
-- cambrian:not-destructive: adds a column, deletes and rewrites nothing.
--
--   surface   '' for the kernel's own tool loop, 'mcp' for a call through the
--             published MCP endpoint (ADR-0126). An object read through the
--             MCP surface counts as exposure to held-back data whatever the
--             principal kind (ADR-0165 D5; owner decision 2026-11-24).
--
-- Rollback: ALTER TABLE ledger_entries DROP COLUMN surface;

ALTER TABLE ledger_entries ADD COLUMN IF NOT EXISTS surface TEXT NOT NULL DEFAULT '';
