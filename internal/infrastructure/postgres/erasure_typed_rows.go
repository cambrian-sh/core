package postgres

import (
	"context"
	"fmt"
)

// eraseTypedRowHistory is the ADR-0161 D12 part of the evidence cascade, run in
// the erase transaction BEFORE the typed rows are deleted:
//
//  1. every observation and event of the erased evidence leaves one
//     typed_row_erasures row per entity it described (an event: per role) —
//     content-free: entity id, property (predicate / event type), kind, source,
//     mapping revision, the clocks a history view admits a row by, the
//     classification it was fenced by, and the erasure. No value, no source_ref,
//     no evidence id. As-of reads report these as erased inputs.
//  2. the rows' retirement state and retirement-log entries are deleted: they
//     are keyed by the row's source_ref, which carries the record's identity.
func eraseTypedRowHistory(ctx context.Context, run *erasureRun, evidenceIDs []string) error {
	if _, err := run.tx.Exec(ctx, `
INSERT INTO typed_row_erasures (request_id, namespace_id, entity_id, row_kind, property, source,
    mapping_revision, applied_at, learned_at, tags, parties, row_tags)
SELECT $2, o.namespace_id, o.entity_id, 'observation', o.predicate, COALESCE(ev.source_id, ''),
    o.mapping_revision, o.created_at, COALESCE(o.learned_at, o.created_at),
    COALESCE(ev.classification, '{}'), COALESCE(ev.parties, '{}'), COALESCE(o.classification, '{}')
FROM observations o LEFT JOIN evidence ev ON ev.id = o.evidence_id
WHERE o.evidence_id = ANY($1)
UNION ALL
SELECT $2, t.namespace_id, r.entity_id, 'event', t.event_type, COALESCE(ev.source_id, ''),
    t.mapping_revision, t.created_at, COALESCE(t.learned_at, t.created_at),
    COALESCE(ev.classification, '{}'), COALESCE(ev.parties, '{}'), COALESCE(t.classification, '{}')
FROM events t JOIN event_roles r ON r.event_id = t.id LEFT JOIN evidence ev ON ev.id = t.evidence_id
WHERE t.evidence_id = ANY($1)`, evidenceIDs, run.requestID); err != nil {
		return fmt.Errorf("erase: typed-row erasure trace: %w", err)
	}
	refs := `SELECT namespace_id, source_ref FROM observations WHERE evidence_id = ANY($1) AND source_ref <> ''
		UNION SELECT namespace_id, source_ref FROM events WHERE evidence_id = ANY($1) AND source_ref <> ''`
	if err := run.exec(ctx, eraseRetirementLog, `DELETE FROM typed_row_retirement_log
		WHERE (namespace_id, source_ref) IN (`+refs+`)`, evidenceIDs); err != nil {
		return err
	}
	return run.exec(ctx, eraseRetirements, `DELETE FROM typed_row_retirements
		WHERE (namespace_id, source_ref) IN (`+refs+`)`, evidenceIDs)
}
